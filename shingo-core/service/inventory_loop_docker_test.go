//go:build docker

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/audit"
	"shingocore/store/bins"
	"shingocore/store/demands"
	"shingocore/store/nodes"
	"shingocore/store/stationlog"
)

// testMarks are the doubt line's count marks these pins read at, 10% each,
// passed in: not the shipped defaults (config display.far_below_zero_pct,
// display.over_range_pct), which TestInventoryPin_ResponseShapes reads.
var testMarks = LoopMarks{FarBelowZeroPct: 10, OverRangePct: 10}

// TestInventoryLoop_ReadsTheRegistry pins that /inventory's rows are the
// registry's: a monitored binding is a row, a binding whose row is gone is not
// one, and a failed read is a failure rather than "nothing is monitored".
func TestInventoryLoop_ReadsTheRegistry(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	at := &nodes.Node{Name: "LOOP-RT-HOME", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(at), "create node")
	createTestBin(t, db, at.ID, "LOOP-RT-BIN", "LOOP-RT", 40)
	_, err := db.SyncDemandRegistry("ST-LOOP", []demands.RegistryEntry{{
		StationUID: "ST-LOOP", CoreNodeName: at.Name, Role: protocol.ClaimRoleConsume, PayloadCode: "LOOP-RT",
		ReplenishUOPThreshold: 50,
	}})
	testutil.MustNoErr(t, err, "seed registry")
	svc := NewInventoryService(db)

	v, err := svc.Loop(context.Background(), time.Now(), 30*time.Minute, testMarks)
	testutil.MustNoErr(t, err, "loop")
	if len(v.Rows) != 1 || v.Rows[0].PayloadCode != "LOOP-RT" || v.Rows[0].InLoop == nil || *v.Rows[0].InLoop != 40 ||
		v.Rows[0].State != LoopBelow {
		t.Fatalf("rows = %+v, want LOOP-RT at 40 below 50", v.Rows)
	}

	_, err = db.Exec(`DELETE FROM demand_registry WHERE payload_code = 'LOOP-RT'`)
	testutil.MustNoErr(t, err, "delete registry rows")
	v, err = svc.Loop(context.Background(), time.Now(), 30*time.Minute, testMarks)
	testutil.MustNoErr(t, err, "loop after delete")
	if len(v.Rows) != 0 {
		t.Errorf("rows %+v after the registry rows went — the page would say a pair is monitored that is not", v.Rows)
	}

	_, err = db.Exec(`ALTER TABLE demand_registry RENAME TO demand_registry_hidden`)
	testutil.MustNoErr(t, err, "hide registry")
	if _, err := svc.Loop(context.Background(), time.Now(), 30*time.Minute, testMarks); err == nil {
		t.Error("a failed registry read returned no error — the page would render it as nothing monitored")
	}
}

// TestInventoryLoop_LineRows pins a line's row end to end through Loop: its
// time left at the node's own rate over the rate window (sourceability's
// spelling: consume ticks drawn at a consume spot, produce ticks made at a
// produce spot; another node's ticks, a tick outside the window and a
// correction are not this line running), and On the way read from the live
// orders. A consume spot drew 10 in 30 minutes (a 180 s cycle) and holds 50,
// with one full coming, folded: a bin on its way does not show a line row;
// a produce spot made 12 (150 s) and holds 22 of 2400.
func TestInventoryLoop_LineRows(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	binAt := map[string]int64{}
	for name, b := range map[string]struct {
		payload string
		uop     int
	}{"ALN_R1": {"P-RIN", 50}, "PLN_R2": {"P-ROUT", 22}, "ALN_R9": {"P-RIN", 80}} {
		n := &nodes.Node{Name: name, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(n), "create node")
		binAt[name] = createTestBin(t, db, n.ID, name+"-BIN", b.payload, b.uop).ID
	}
	_, err := db.Exec(`INSERT INTO process_styles (process_id, style_id, is_active) VALUES ('LINE-R', 'S1', true)`)
	testutil.MustNoErr(t, err, "seed style")
	_, err = db.Exec(`INSERT INTO style_claims (process_id, style_id, core_node_name, role, swap_mode, payload_code, uop_capacity, reorder_point)
		VALUES ('LINE-R', 'S1', 'ALN_R1', 'consume', 'single_robot', 'P-RIN', 132, 20),
		       ('LINE-R', 'S1', 'PLN_R2', 'produce', 'single_robot', 'P-ROUT', 2400, 0)`)
	testutil.MustNoErr(t, err, "seed claims")
	tick := func(node, payload, reason string, before, after int, minsAgo int) {
		t.Helper()
		var id int64
		err := db.QueryRow(`INSERT INTO bin_uop_ledger (bin_id, node_id, before_uop, after_uop, op, reason, source, payload_code, actor,
			station_uid, applied_at)
			VALUES ($1, (SELECT id FROM nodes WHERE name = $2), $3, $4, 'bin_uop_delta', $5, 'edge', $6, 'edge:test', 'LINE-R-STN',
			        NOW() - make_interval(mins => $7)) RETURNING id`, binAt[node], node, before, after, reason, payload, minsAgo).Scan(&id)
		testutil.MustNoErr(t, err, "seed tick")
		testdb.CopyDrawToHistory(t, db.DB, id)
	}
	tick("ALN_R1", "P-RIN", "consume_tick", 60, 54, 5)        // drew 6
	tick("ALN_R1", "P-RIN", "consume_tick", 54, 50, 10)       // drew 4
	tick("ALN_R1", "P-RIN", "consume_tick", 200, 150, 45)     // outside the 30 minutes
	tick("ALN_R1", "P-RIN", "operator_correction", 90, 40, 5) // not the line running
	tick("ALN_R9", "P-RIN", "consume_tick", 100, 80, 5)       // another node
	tick("PLN_R2", "P-ROUT", "produce_tick", 10, 22, 5)       // made 12
	_, err = db.Exec(`INSERT INTO orders (edge_uuid, order_type, status, payload_code, delivery_node)
		VALUES ('rin-coming', 'retrieve', 'in_transit', 'P-RIN', 'ALN_R1')`)
	testutil.MustNoErr(t, err, "seed order")

	v, err := NewInventoryService(db).Loop(context.Background(), time.Now(), 30*time.Minute, testMarks)
	testutil.MustNoErr(t, err, "loop")
	got := map[string]LoopRow{}
	for _, r := range v.Rows {
		if r.Kind == "line" {
			got[r.Node] = r
		}
	}
	in, out := got["ALN_R1"], got["PLN_R2"]
	t.Logf("PIN inventory-4/line-rows consume cycle=%v left=%v coming=%d; produce cycle=%v left=%v",
		deref(in.CycleSeconds), deref(in.CoverSeconds), in.Coming, deref(out.CycleSeconds), deref(out.CoverSeconds))
	if in.Role != "consume" || in.InBin == nil || *in.InBin != 50 || deref(in.CycleSeconds) != 180.0 ||
		deref(in.CoverSeconds) != 9000.0 || in.Coming != 1 || in.Look || in.Beyond {
		t.Errorf("consume row = %+v, want 50 in the bin, a 180 s cycle, 9000 s left, 1 coming, folded, not beyond", in)
	}
	if out.Role != "produce" || out.InBin == nil || *out.InBin != 22 || deref(out.CycleSeconds) != 150.0 ||
		deref(out.CoverSeconds) != 2378*150.0 || out.Coming != 0 || out.Look {
		t.Errorf("produce row = %+v, want 22 in the bin, a 150 s cycle, 2378 x 150 s left, nothing coming, folded", out)
	}
	if _, ok := got["ALN_R9"]; ok {
		t.Error("a node no running style claims is a line row")
	}
}

// TestInventoryLoop_LiveOrders pins the live orders a line's On the way reads:
// every non-terminal order not yet delivered. A delivered bin is at its node
// already; a finished order is gone.
func TestInventoryLoop_LiveOrders(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	for _, o := range []struct{ uuid, status string }{
		{"live-queued", "queued"}, {"live-moving", "in_transit"}, {"live-delivered", "delivered"}, {"live-done", "confirmed"},
		{"live-failed", "failed"},
	} {
		_, err := db.Exec(`INSERT INTO orders (edge_uuid, order_type, status, payload_code, delivery_node)
			VALUES ($1, 'retrieve', $2, 'P-LIVE', 'ALN_LIVE')`, o.uuid, o.status)
		testutil.MustNoErr(t, err, "seed order "+o.uuid)
	}
	live, err := db.LoopLiveOrders()
	testutil.MustNoErr(t, err, "loop live orders")
	n := 0
	for _, o := range live {
		if o.DeliveryNode == "ALN_LIVE" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("live orders to ALN_LIVE = %d, want 2 (queued and in transit; not delivered, confirmed or failed)", n)
	}
}

// TestInventoryLoop_LineStation pins the Edge a line's cell reorder point is
// set on: the edge's display name for the style's station.
func TestInventoryLoop_LineStation(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, err := db.Exec(`INSERT INTO process_styles (process_id, style_id, is_active, station_uid) VALUES ('LINE-E4', 'S1', true, 'stn-e4');
		INSERT INTO style_claims (process_id, style_id, core_node_name, role, swap_mode, payload_code, uop_capacity, reorder_point)
		VALUES ('LINE-E4', 'S1', 'PLN_E4', 'produce', 'single_robot', 'P-E4FG', 30, 4)`)
	testutil.MustNoErr(t, err, "seed claims")
	_, err = db.Exec(`INSERT INTO edge_registry (station_uid, display_name) VALUES ('stn-e4', 'Line E4')`)
	testutil.MustNoErr(t, err, "seed edge")
	claims, err := db.LoopClaims()
	testutil.MustNoErr(t, err, "loop claims")
	station := ""
	for _, c := range claims {
		if c.CoreNodeName == "PLN_E4" {
			station = c.Station
		}
	}
	if station != "Line E4" {
		t.Errorf("line station = %q, want the edge's display name", station)
	}
}

// TestInventoryLoop_OnTheWayIsQueuedOrInTransit pins a position's On the way:
// orders to it that are queued or in transit. A bin delivered and waiting for
// its confirm is already there, and a finished order is gone.
func TestInventoryLoop_OnTheWayIsQueuedOrInTransit(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: "OTW-HOME", Enabled: true}), "create node")
	_, err := db.SyncDemandRegistry("ST-OTW", []demands.RegistryEntry{
		{StationUID: "ST-OTW", CoreNodeName: "OTW-HOME", Role: protocol.ClaimRoleConsume, PayloadCode: "P-OTW", ReplenishUOPThreshold: 50},
	})
	testutil.MustNoErr(t, err, "seed registry")
	for _, o := range []struct{ uuid, status string }{
		{"otw-queued", "queued"}, {"otw-moving", "in_transit"}, {"otw-delivered", "delivered"}, {"otw-done", "confirmed"},
	} {
		_, err := db.Exec(`INSERT INTO orders (edge_uuid, order_type, status, payload_code, delivery_node)
			VALUES ($1, 'retrieve_empty', $2, 'P-OTW', 'OTW-HOME')`, o.uuid, o.status)
		testutil.MustNoErr(t, err, "seed order "+o.uuid)
	}
	bindings, err := db.LoopBindings(time.Now().AddDate(0, 0, -LoopLeadDays), time.Now())
	testutil.MustNoErr(t, err, "loop bindings")
	got := -1
	for _, b := range bindings {
		if b.CoreNodeName == "OTW-HOME" {
			got = b.Coming
		}
	}
	if got != 2 {
		t.Errorf("on the way = %d, want 2 (queued and in transit; not delivered, not confirmed)", got)
	}
}

// TestInventoryLoop_CompletedL1IsPerPosition pins the count behind "no
// suggestion until the home has a completed L1 cycle" (I9): threshold
// retrieve_empty orders delivered to the position and confirmed inside the
// window. One queued and never completed (SPR's SMN_020) does not count, nor
// one delivered to another home, nor one completed before the window.
func TestInventoryLoop_CompletedL1IsPerPosition(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	for _, name := range []string{"L1-HOME-A", "L1-HOME-B"} {
		testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: name, Enabled: true}), "create node")
	}
	_, err := db.SyncDemandRegistry("ST-L1", []demands.RegistryEntry{
		{StationUID: "ST-L1", CoreNodeName: "L1-HOME-A", Role: protocol.ClaimRoleConsume, PayloadCode: "P-L1", ReplenishUOPThreshold: 50},
		{StationUID: "ST-L1", CoreNodeName: "L1-HOME-B", Role: protocol.ClaimRoleConsume, PayloadCode: "P-L1", ReplenishUOPThreshold: 50},
	})
	testutil.MustNoErr(t, err, "seed registry")
	order := func(uuid, node, kind string, confirmedAgo string) {
		t.Helper()
		var origin string
		testutil.MustNoErr(t, db.QueryRow(`INSERT INTO demand_origins (origin_id, episode_key, kind)
			VALUES (gen_random_uuid(), $1, $2) RETURNING origin_id`, uuid, kind).Scan(&origin), "origin")
		var id int64
		testutil.MustNoErr(t, db.QueryRow(`INSERT INTO orders (edge_uuid, order_type, status, payload_code, delivery_node, origin_id)
			VALUES ($1, 'retrieve_empty', 'confirmed', 'P-L1', $2, $3) RETURNING id`, uuid, node, origin).Scan(&id), "order")
		if confirmedAgo != "" {
			_, err := db.Exec(`INSERT INTO order_history (order_id, status, created_at) VALUES ($1, 'confirmed', NOW() - $2::interval)`,
				id, confirmedAgo)
			testutil.MustNoErr(t, err, "history")
		}
	}
	order("l1-a-done", "L1-HOME-A", protocol.EpisodeKindThreshold, "1 hour")
	order("l1-a-old", "L1-HOME-A", protocol.EpisodeKindThreshold, "20 days")
	order("l1-a-cell", "L1-HOME-A", protocol.EpisodeKindCell, "1 hour")
	order("l1-b-never", "L1-HOME-B", protocol.EpisodeKindThreshold, "")

	bindings, err := db.LoopBindings(time.Now().AddDate(0, 0, -LoopLeadDays), time.Now())
	testutil.MustNoErr(t, err, "loop bindings")
	got := map[string]int{}
	for _, b := range bindings {
		got[b.CoreNodeName] = b.CompletedL1
	}
	t.Logf("PIN inventory-2/completed-l1 %v", got)
	if got["L1-HOME-A"] != 1 || got["L1-HOME-B"] != 0 {
		t.Errorf("completed L1 cycles = %v, want L1-HOME-A 1 and L1-HOME-B 0", got)
	}
}

// TestInventoryLoop_PartsWithNoCart pins Look's arm for a line's parts with no
// cart, through Loop. A swap's gap stays dark, and out of the default view
// (a swap in progress is not beyond), at every point from the lift to the
// landing: A lifted off the consume seat, the order bringing B behind it
// (acknowledged, in transit, staged, in transit), the station drawing on A
// before it hears the lift and with no cart after, banded over 1, 5, 10, 25
// and 50 parts; then B lands, the order delivered. The produce seat Core holds
// no cart at (ALN_010's shape: told 90 from before the log, stopped, nothing
// coming) lights with its parts at each point, and an empty on its way darkens
// it. Loop's clock moved a year either way changes nothing.
func TestInventoryLoop_PartsWithNoCart(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	const station = "edge-nocart.loop"
	ids := map[string]int64{}
	for _, name := range []string{"ALN_NC1", "PLN_NC2", "SMN_NC1"} {
		n := &nodes.Node{Name: name, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(n), "create node")
		ids[name] = n.ID
	}
	for _, q := range []string{
		`INSERT INTO process_styles (process_id, style_id, is_active, station_uid) VALUES ('LINE-NC', 'S1', true, $1)`,
		`INSERT INTO style_claims (process_id, style_id, core_node_name, role, swap_mode, payload_code, uop_capacity, reorder_point)
		VALUES ('LINE-NC', 'S1', 'ALN_NC1', 'consume', 'single_robot', 'P-NCIN', 100, 20),
		       ('LINE-NC', 'S1', 'PLN_NC2', 'produce', 'single_robot', 'P-NCOUT', 100, 0)`,
		`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 0)`,
	} {
		var err error
		if strings.Contains(q, "$1") {
			_, err = db.Exec(q, station)
		} else {
			_, err = db.Exec(q)
		}
		testutil.MustNoErr(t, err, "seed the line and its station")
	}
	a := createTestBin(t, db, ids["ALN_NC1"], "NC-A", "P-NCIN", 60).ID
	b := createTestBin(t, db, ids["SMN_NC1"], "NC-B", "P-NCIN", 100).ID
	next := int64(1)
	ship := func(kind string, body any) {
		t.Helper()
		raw, err := json.Marshal(body)
		testutil.MustNoErr(t, err, "a row body")
		row, err := json.Marshal(protocol.LogRow{ID: next, Kind: kind, Body: raw})
		testutil.MustNoErr(t, err, "a row")
		res, err := db.ApplyLogPage(stationlog.DecodePage(station, protocol.LogPage{Era: 1, First: next,
			Rows: []json.RawMessage{row}}), nil)
		testutil.MustNoErr(t, err, "apply the page")
		if res.Outcome != stationlog.Stored {
			t.Fatalf("row %d: %+v, want stored", next, res)
		}
		next++
	}
	draw := func(node string, in protocol.StrokeInput, cart int64, told int64) {
		t.Helper()
		ship("draw", map[string]any{"seat": 11, "node": node, "rule": protocol.CountRuleVersion, "in": in,
			"out": protocol.Stroke(in), "cart": cart, "told": told})
	}
	consume := func(parts int, cart int64) protocol.StrokeInput {
		return protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume, Pack: 100},
			Part: "P-NCIN", Parts: parts, CartPresent: cart != 0, CartPart: "P-NCIN", CartPartRecorded: cart != 0, Count: 50}
	}
	produce := func(parts int) protocol.StrokeInput {
		return protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleProduce, Pack: 100},
			Part: "P-NCOUT", Parts: parts, Stopped: true}
	}
	// place moves cart as Core's move writes it: a placement stamped seq whose
	// side at a node of the station's names the station, era 1 and the row
	// Core has applied; the cart's node with it.
	place := func(seq, cart int64, from, to string) {
		t.Helper()
		side := func(node string) (any, any, any, any) {
			if node == "" {
				return nil, nil, nil, nil
			}
			if node == "SMN_NC1" {
				return ids[node], nil, nil, nil
			}
			return ids[node], station, int64(1), next - 1
		}
		fromID, fromSt, fromEra, fromAp := side(from)
		toID, toSt, toEra, toAp := side(to)
		source := "arrival"
		if to == "" {
			source = "lift"
		}
		_, err := db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, from_node_id, to_node_id,
				from_station_uid, from_era, from_applied, to_station_uid, to_era, to_applied)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			seq, cart, source, fromID, toID, fromSt, fromEra, fromAp, toSt, toEra, toAp)
		testutil.MustNoErr(t, err, "a placement")
		_, err = db.Exec(`UPDATE bins SET node_id = $2 WHERE id = $1`, cart, toID)
		testutil.MustNoErr(t, err, "the cart's node")
	}
	setOrder := func(status string) {
		t.Helper()
		_, err := db.Exec(`INSERT INTO orders (edge_uuid, station_uid, order_type, status, payload_code, delivery_node)
			VALUES ('nc-bring-b', $1, 'retrieve', $2, 'P-NCIN', 'ALN_NC1')
			ON CONFLICT (edge_uuid) WHERE edge_uuid <> '' DO UPDATE SET status = EXCLUDED.status`, station, status)
		testutil.MustNoErr(t, err, "the order bringing B")
	}
	rows := func(now time.Time) (LoopRow, LoopRow) {
		t.Helper()
		v, err := NewInventoryService(db).Loop(context.Background(), now, 30*time.Minute, testMarks)
		testutil.MustNoErr(t, err, "loop")
		var in, out LoopRow
		for _, r := range v.Rows {
			switch r.Node {
			case "ALN_NC1":
				in = r
			case "PLN_NC2":
				out = r
			}
		}
		return in, out
	}
	check := func(point string, wantGap, wantOut int) {
		t.Helper()
		for _, now := range []time.Time{time.Now(), time.Now().AddDate(1, 0, 0), time.Now().AddDate(-1, 0, 0)} {
			in, out := rows(now)
			if in.NoCart != wantGap || in.Look || out.NoCart != wantOut || (wantOut > 0 && !out.Look) {
				t.Fatalf("%s (clock %s): the gap's seat reads %d parts with no cart (look %v), ALN_010's shape %d (look %v); "+
					"want %d and %d, the gap's folded and the latter shown", point, now.Format(time.DateOnly), in.NoCart, in.Look, out.NoCart,
					out.Look, wantGap, wantOut)
			}
		}
	}

	place(101, a, "", "ALN_NC1")
	ship("told", map[string]any{"word": "landing", "node": "ALN_NC1", "stamp": 101, "cart": a})
	draw("ALN_NC1", consume(3, a), a, 101)
	setOrder("acknowledged")
	place(102, a, "ALN_NC1", "")
	check("A lifted, the station not told", 0, 0)
	draw("ALN_NC1", consume(2, a), a, 101)
	ship("told", map[string]any{"word": "pickup", "node": "ALN_NC1", "stamp": 102})
	made := 0
	for i, parts := range []int{1, 4, 5, 15, 25} {
		setOrder([]string{"acknowledged", "in_transit", "staged", "in_transit", "in_transit"}[i])
		draw("ALN_NC1", consume(parts, 0), 0, 102)
		draw("PLN_NC2", produce(parts), 0, 90)
		made += parts
		check(fmt.Sprintf("%d parts into the gap", made), 0, made)
	}
	place(103, b, "SMN_NC1", "ALN_NC1")
	setOrder("delivered")
	check("B landed, the order delivered", 0, made)
	ship("told", map[string]any{"word": "landing", "node": "ALN_NC1", "stamp": 103, "cart": b})
	draw("ALN_NC1", consume(1, b), b, 103)
	check("drawing on B", 0, made)

	_, err := db.Exec(`INSERT INTO orders (edge_uuid, station_uid, order_type, status, delivery_node)
		VALUES ('nc-empty', $1, 'retrieve_empty', 'in_transit', 'PLN_NC2')`, station)
	testutil.MustNoErr(t, err, "an empty on its way")
	check("an empty on its way to the produce seat", 0, 0)
}

// TestInventoryLoop_DoubtReasons pins the doubt line's new reasons through
// Loop, over Core's tables as K7 writes them: a cart declared 20 and drawn 31
// folds to -11, under the mark of -10 on a pack of 100 though its stored count
// reads 5, and is named again for the two that differ; one declared 100 with 11 made folds to 111, over 110; one declared
// 100 with 10 made, at its mark, is named for nothing. A seat holding a cart
// Core retired, where Core holds none, names that cart; a seat holding a cart
// where Core holds another names both; a seat holding none where Core holds
// one, its latest draw flagged, names Core's, and one whose draw stood is not
// named. The marks are the view's.
func TestInventoryLoop_DoubtReasons(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, err := db.Exec(`INSERT INTO payloads (code, uop_capacity) VALUES ('P-DBT', 100)`)
	testutil.MustNoErr(t, err, "the part")
	at := &nodes.Node{Name: "LOOP-DBT", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(at), "the node")
	low := createTestBin(t, db, at.ID, "DBT-LOW", "P-DBT", 5)
	high := createTestBin(t, db, at.ID, "DBT-HIGH", "P-DBT", 111)
	edge := createTestBin(t, db, at.ID, "DBT-EDGE", "P-DBT", 110)
	gone := createTestBin(t, db, at.ID, "DBT-GONE", "P-DBT", 0)
	held := createTestBin(t, db, at.ID, "DBT-HELD", "P-DBT", 40)
	core := createTestBin(t, db, at.ID, "DBT-CORE", "P-DBT", 40)
	empty := createTestBin(t, db, at.ID, "DBT-EMPTY", "P-DBT", 40)
	stood := createTestBin(t, db, at.ID, "DBT-STOOD", "P-DBT", 40)
	const st = "edge-doubt.loop"
	id := int64(0)
	fold := func(cart int64, declared, parts, rows int) {
		_, err := db.Exec(`INSERT INTO bin_declarations (bin_id, count, op, stamp) VALUES ($1, $2, 'set_for_production', 0)`,
			cart, declared)
		testutil.MustNoErr(t, err, "declare")
		for range rows {
			id++
			_, err := db.Exec(`INSERT INTO station_log_verdicts (station_uid, era, id, kind, node, verdict, cart, parts, stay_seq)
				VALUES ($1, 1, $2, 'draw', 'LOOP-DBT', 'stands', $3, $4, 1)`, st, id, cart, parts)
			testutil.MustNoErr(t, err, "a verdict")
		}
	}
	fold(low.ID, 20, -1, 31)
	fold(high.ID, 100, 1, 11)
	fold(edge.ID, 100, 1, 10)
	_, err = db.Exec(`UPDATE bins SET status = 'retired' WHERE id = $1`, gone.ID)
	testutil.MustNoErr(t, err, "retire")
	for seat, c := range [][2]int64{{gone.ID, 0}, {held.ID, core.ID}, {0, empty.ID}, {0, stood.ID}} {
		_, err := db.Exec(`INSERT INTO station_log_corrections (station_uid, seat, node, kind, cart, seat_cart, as_of_era, as_of,
			cause, state) VALUES ($1, $2, 'LOOP-DBT', 'seat', $3, $4, 1, $5, 'a flagged draw', 'held')`, st, seat+1, c[1], c[0], 100+seat)
		testutil.MustNoErr(t, err, "a seat correction")
	}
	// The empty seats' row-4 draws, at their corrections' rows: flagged, and
	// one that stood.
	for seat, verdict := range map[int]string{3: "flagged", 4: "stands"} {
		_, err := db.Exec(`INSERT INTO station_log_verdicts (station_uid, era, id, kind, seat, node, m6_row, verdict)
			VALUES ($1, 1, $2, 'draw', $3, 'LOOP-DBT', 4, $4)`, st, 100+seat-1, seat, verdict)
		testutil.MustNoErr(t, err, "an empty seat's draw")
	}
	v, err := NewInventoryService(db).Loop(context.Background(), time.Now(), 30*time.Minute, testMarks)
	testutil.MustNoErr(t, err, "loop")
	got := []string{}
	for _, d := range v.Doubt {
		if d.Node != at.Name {
			continue
		}
		item := fmt.Sprintf("%s %s", d.Label, d.Reason)
		if d.Count != nil && d.Mark != nil {
			item += fmt.Sprintf(" %d/%d of %d", *d.Count, *d.Mark, d.Pack)
		}
		if d.CoreCart != 0 {
			item += " against " + d.CoreCartLabel
		}
		got = append(got, item)
	}
	want := []string{"DBT-EMPTY empty_seat", "DBT-GONE retired", "DBT-HELD another_cart against DBT-CORE",
		"DBT-HIGH over_range 111/110 of 100", "DBT-LOW far_below_zero -11/-10 of 100", "DBT-LOW counts_apart"} // the line's order: by node, then label
	if strings.Join(got, "; ") != strings.Join(want, "; ") {
		t.Errorf("the doubt line at the node: %q, want %q", got, want)
	}
	if v.Marks != testMarks {
		t.Errorf("the view's marks %+v, want %+v", v.Marks, testMarks)
	}
}

// TestInventoryLoop_FlaggedDrawsListTheBinUntilAPersonCountsIt pins the doubt
// line's parts not placed through Loop, over Core's tables as the page apply
// writes them. Cart A, declared 60, stands at a consume seat; Core lifts it to
// storage and sets B down there, and the station, told of neither, goes on
// drawing on A: each draw is flagged (M6 row 8) and moves no count. A is
// listed with the parts of its draws since its count, one each, banded over
// 1, 3 and 8; a count the station declares at its row takes the earlier ones
// off and the next two are listed; a person's count at Core takes A off, and a
// draw of A's old stay arriving after it does not list it again. C, whose
// draws all stand, and B, charged nothing, are never listed.
func TestInventoryLoop_FlaggedDrawsListTheBinUntilAPersonCountsIt(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	const station = "edge-unplaced.loop"
	ids := map[string]int64{}
	for _, name := range []string{"ALN_FL1", "ALN_FL2", "SMN_FL1"} {
		n := &nodes.Node{Name: name, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(n), "create node")
		ids[name] = n.ID
	}
	for _, q := range []string{
		`INSERT INTO payloads (code, uop_capacity) VALUES ('P-FL', 100)`,
		`INSERT INTO process_styles (process_id, style_id, is_active, station_uid) VALUES ('LINE-FL', 'S1', true, $1)`,
		`INSERT INTO style_claims (process_id, style_id, core_node_name, role, swap_mode, payload_code, uop_capacity, reorder_point)
		VALUES ('LINE-FL', 'S1', 'ALN_FL1', 'consume', 'single_robot', 'P-FL', 100, 20),
		       ('LINE-FL', 'S1', 'ALN_FL2', 'consume', 'single_robot', 'P-FL', 100, 20)`,
		`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 0)`,
	} {
		var err error
		if strings.Contains(q, "$1") {
			_, err = db.Exec(q, station)
		} else {
			_, err = db.Exec(q)
		}
		testutil.MustNoErr(t, err, "seed the line and its station")
	}
	a := createTestBin(t, db, ids["ALN_FL1"], "FL-A", "P-FL", 60)
	b := createTestBin(t, db, ids["SMN_FL1"], "FL-B", "P-FL", 100).ID
	c := createTestBin(t, db, ids["ALN_FL2"], "FL-C", "P-FL", 60).ID
	for _, cart := range []int64{a.ID, c} {
		_, err := db.Exec(`INSERT INTO bin_declarations (bin_id, count, op, stamp) VALUES ($1, 60, 'set_for_production', 0)`, cart)
		testutil.MustNoErr(t, err, "declare")
	}
	next := int64(1)
	ship := func(kind string, body any) {
		t.Helper()
		raw, err := json.Marshal(body)
		testutil.MustNoErr(t, err, "a row body")
		row, err := json.Marshal(protocol.LogRow{ID: next, Kind: kind, Body: raw})
		testutil.MustNoErr(t, err, "a row")
		res, err := db.ApplyLogPage(stationlog.DecodePage(station, protocol.LogPage{Era: 1, First: next,
			Rows: []json.RawMessage{row}}), nil)
		testutil.MustNoErr(t, err, "apply the page")
		if res.Outcome != stationlog.Stored {
			t.Fatalf("row %d: %+v, want stored", next, res)
		}
		next++
	}
	draw := func(seat int64, node string, cart, told int64) {
		t.Helper()
		in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume, Pack: 100},
			Part: "P-FL", Parts: 1, CartPresent: true, CartPart: "P-FL", CartPartRecorded: true, Count: 50}
		ship("draw", map[string]any{"seat": seat, "node": node, "rule": protocol.CountRuleVersion, "in": in,
			"out": protocol.Stroke(in), "cart": cart, "told": told})
	}
	// place moves cart as Core's move writes it: a placement stamped seq whose
	// side at a seat names the station, era 1 and the row Core has applied.
	place := func(seq, cart int64, from, to string) {
		t.Helper()
		side := func(node string) (any, any, any, any) {
			switch node {
			case "":
				return nil, nil, nil, nil
			case "SMN_FL1":
				return ids[node], nil, nil, nil
			}
			return ids[node], station, int64(1), next - 1
		}
		fromID, fromSt, fromEra, fromAp := side(from)
		toID, toSt, toEra, toAp := side(to)
		source := "move"
		if from == "" {
			source = "arrival"
		}
		_, err := db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, from_node_id, to_node_id,
				from_station_uid, from_era, from_applied, to_station_uid, to_era, to_applied)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			seq, cart, source, fromID, toID, fromSt, fromEra, fromAp, toSt, toEra, toAp)
		testutil.MustNoErr(t, err, "a placement")
		_, err = db.Exec(`UPDATE bins SET node_id = $2 WHERE id = $1`, cart, toID)
		testutil.MustNoErr(t, err, "the cart's node")
	}
	check := func(when string, want ...string) {
		t.Helper()
		v, err := NewInventoryService(db).Loop(context.Background(), time.Now(), 30*time.Minute, testMarks)
		testutil.MustNoErr(t, err, "loop")
		got := []string{}
		for _, d := range v.Doubt {
			if d.BinID == a.ID || d.BinID == b || d.BinID == c {
				got = append(got, fmt.Sprintf("%s %s %d", d.Label, d.Reason, d.Parts))
			}
		}
		if strings.Join(got, "; ") != strings.Join(want, "; ") {
			t.Fatalf("%s: the doubt line names %q, want %q", when, got, want)
		}
	}

	place(101, a.ID, "", "ALN_FL1")
	ship("told", map[string]any{"word": "landing", "node": "ALN_FL1", "stamp": 101, "cart": a.ID})
	place(102, c, "", "ALN_FL2")
	ship("told", map[string]any{"word": "landing", "node": "ALN_FL2", "stamp": 102, "cart": c})
	draw(11, "ALN_FL1", a.ID, 101)
	for range 3 {
		draw(12, "ALN_FL2", c, 102)
	}
	check("every draw stood")

	place(103, a.ID, "ALN_FL1", "SMN_FL1")
	place(104, b, "SMN_FL1", "ALN_FL1")
	flagged := 0
	for _, n := range []int{1, 2, 5} {
		for range n {
			draw(11, "ALN_FL1", a.ID, 101)
		}
		flagged += n
		check(fmt.Sprintf("%d draws on A flagged", flagged), fmt.Sprintf("FL-A unplaced %d", flagged))
	}
	f, err := stationlog.Fold(db.DB, a.ID)
	testutil.MustNoErr(t, err, "fold A")
	if f.Count != 59 || f.Rows != 1 || f.Flagged != flagged {
		t.Errorf("A folds to %+v, want 59 from the one draw that stood, and %d flagged that move no count", f, flagged)
	}

	_, err = db.Exec(`WITH stored AS (UPDATE bins SET uop_remaining = 57 WHERE id = $1)
		INSERT INTO bin_declarations (bin_id, count, op, station_uid, era, anchor, edge, stamp)
		VALUES ($1, 57, 'cycle_count', $2, 1, $3, true, (SELECT max(seq) FROM bin_placements WHERE bin_id = $1))`,
		a.ID, station, next-1)
	testutil.MustNoErr(t, err, "a count the station declares at its row")
	check("a count declared at the station's row after them")
	draw(11, "ALN_FL1", a.ID, 101)
	draw(11, "ALN_FL1", a.ID, 101)
	check("two more draws after that count", "FL-A unplaced 2")

	counted, err := db.GetBin(a.ID)
	testutil.MustNoErr(t, err, "read A")
	_, err = newBinSvc(db).RecordCount(counted, 50, "counter")
	testutil.MustNoErr(t, err, "a person counts A at Core")
	check("a person counted A")
	draw(11, "ALN_FL1", a.ID, 101)
	check("a draw of A's old stay arriving after the person's count")
}

// TestInventoryLoop_AStationRestoredListsItsBinsUntilAPersonCountsThem: a
// station's era 1 closed before row 5, into era 2. Listed as "station
// restored", with their pack: a bin a verdict at row 6 placed, one a count
// declared at row 7 names, and one the first count since the close (m6_row 9,
// era 2) charged. Not listed: a bin only a row below the close placed, and a
// retired one. A person's count at Core (BinService.RecordCount) takes a bin
// off; a count declared before the close does not.
func TestInventoryLoop_AStationRestoredListsItsBinsUntilAPersonCountsThem(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, err := db.Exec(`INSERT INTO payloads (code, uop_capacity) VALUES ('P-RST', 100)`)
	testutil.MustNoErr(t, err, "the part")
	at := &nodes.Node{Name: "LOOP-RST", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(at), "the node")
	hit := createTestBin(t, db, at.ID, "RST-HIT", "P-RST", 40)
	named := createTestBin(t, db, at.ID, "RST-NAMED", "P-RST", 30)
	caught := createTestBin(t, db, at.ID, "RST-CAUGHT", "P-RST", 40)
	below := createTestBin(t, db, at.ID, "RST-BELOW", "P-RST", 40)
	gone := createTestBin(t, db, at.ID, "RST-GONE", "P-RST", 40)
	const st = "edge-restored.loop"
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO bin_declarations (bin_id, count, op, stamp) VALUES ($1, 40, 'cycle_count', 0)`, []any{hit.ID}},
		{`INSERT INTO station_log_eras (station_uid, era, closed_before, applied_id, next_era, declared_through)
			VALUES ($1, 1, 5, 8, 2, (SELECT max(id) FROM bin_declarations))`, []any{st}},
		{`INSERT INTO station_log_verdicts (station_uid, era, id, kind, node, verdict, cart, parts) VALUES
			($1, 1, 6, 'draw', 'LOOP-RST', 'stands', $2, -1), ($1, 1, 3, 'draw', 'LOOP-RST', 'stands', $3, -1),
			($1, 1, 8, 'draw', 'LOOP-RST', 'stands', $4, -1)`, []any{st, hit.ID, below.ID, gone.ID}},
		{`INSERT INTO bin_declarations (bin_id, count, op, station_uid, era, anchor, edge, stamp)
			VALUES ($2, 30, 'released_partial', $1, 1, 7, true, 0)`, []any{st, named.ID}},
		{`INSERT INTO station_log_verdicts (station_uid, era, id, kind, node, m6_row, verdict, cart, parts, catch_up)
			VALUES ($1, 2, 3, 'draw', 'LOOP-RST', 9, 'flagged', $2, -5, true)`, []any{st, caught.ID}},
		{`UPDATE bins SET status = 'retired' WHERE id = $1`, []any{gone.ID}},
	} {
		_, err := db.Exec(q.sql, q.args...)
		testutil.MustNoErr(t, err, q.sql)
	}
	doubt := func() []string {
		v, err := NewInventoryService(db).Loop(context.Background(), time.Now(), 30*time.Minute, testMarks)
		testutil.MustNoErr(t, err, "loop")
		got := []string{}
		for _, d := range v.Doubt {
			if d.Node == at.Name {
				got = append(got, fmt.Sprintf("%s %s of %d", d.Label, d.Reason, d.Pack))
			}
		}
		return got
	}
	want := []string{"RST-CAUGHT station_restored of 100", "RST-HIT station_restored of 100",
		"RST-NAMED station_restored of 100"}
	if got := doubt(); strings.Join(got, "; ") != strings.Join(want, "; ") {
		t.Errorf("the doubt line at the node: %q, want %q", got, want)
	}
	counted, err := db.GetBin(hit.ID)
	testutil.MustNoErr(t, err, "read the bin")
	_, err = newBinSvc(db).RecordCount(counted, 38, "counter")
	testutil.MustNoErr(t, err, "a person counts RST-HIT")
	if got := doubt(); strings.Join(got, "; ") != strings.Join(want[0:1], "; ")+"; "+want[2] {
		t.Errorf("after a person counts RST-HIT the doubt line at the node: %q, want %q", got, []string{want[0], want[2]})
	}
}

// catchUpLine is one station's consume seat at node CU-SEAT over Core's tables
// as the page apply writes them, for the doubt list's catch-up pins: carts of
// part P-CU (pack 2,000) wait at CU-STORE with their counts declared; arrive
// and leave stamp a placement onto or off the seat as Core's writers do, its
// seat side naming the station at era 1 and the row Core has applied; ship
// applies one row of the station's log as one page.
type catchUpLine struct {
	t       *testing.T
	db      *store.DB
	station string
	seat    int64 // CU-SEAT's id
	storage int64 // CU-STORE's id
	next    int64 // the log's next row
}

func newCatchUpLine(t *testing.T, station string) *catchUpLine {
	t.Helper()
	l := &catchUpLine{t: t, db: testDB(t), station: station, next: 1}
	for name, id := range map[string]*int64{"CU-SEAT": &l.seat, "CU-STORE": &l.storage} {
		n := &nodes.Node{Name: name, Enabled: true}
		testutil.MustNoErr(t, l.db.CreateNode(n), "create node "+name)
		*id = n.ID
	}
	_, err := l.db.Exec(`INSERT INTO payloads (code, uop_capacity) VALUES ('P-CU', 2000)`)
	testutil.MustNoErr(t, err, "the part")
	_, err = l.db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 0)`, station)
	testutil.MustNoErr(t, err, "the station at era 1")
	return l
}

// cart is a cart labelled label holding count of P-CU in storage, that count
// declared at no station.
func (l *catchUpLine) cart(label string, count int) int64 {
	l.t.Helper()
	id := createTestBin(l.t, l.db, l.storage, label, "P-CU", count).ID
	_, err := l.db.Exec(`INSERT INTO bin_declarations (bin_id, count, op, stamp)
		VALUES ($1, $2, 'set_for_production', 0)`, id, count)
	testutil.MustNoErr(l.t, err, "declare "+label)
	return id
}

// arrive and leave stamp cart's placement at seq from storage onto the seat,
// or off it back to storage, written by source (bin_placements.source).
func (l *catchUpLine) arrive(seq, cart int64, source string) { l.place(seq, cart, source, true) }
func (l *catchUpLine) leave(seq, cart int64, source string)  { l.place(seq, cart, source, false) }

func (l *catchUpLine) place(seq, cart int64, source string, onto bool) {
	l.t.Helper()
	q := `INSERT INTO bin_placements (seq, bin_id, source, from_node_id, to_node_id, to_station_uid, to_era, to_applied)
		VALUES ($1, $2, $3, $4, $5, $6, 1, $7)`
	from, to := l.storage, l.seat
	if !onto {
		q = `INSERT INTO bin_placements (seq, bin_id, source, from_node_id, to_node_id, from_station_uid, from_era,
			from_applied) VALUES ($1, $2, $3, $4, $5, $6, 1, $7)`
		from, to = l.seat, l.storage
	}
	_, err := l.db.Exec(q, seq, cart, source, from, to, l.station, l.next-1)
	testutil.MustNoErr(l.t, err, "a placement")
	_, err = l.db.Exec(`UPDATE bins SET node_id = $2 WHERE id = $1`, cart, to)
	testutil.MustNoErr(l.t, err, "the cart's node")
}

// ship applies one row of kind with body as the station's next row, one page,
// as Core's message handler does (messaging HandleLogPage): a person's count
// declared at its row, what a catch-up's split took as used recorded.
func (l *catchUpLine) ship(kind string, body any) {
	l.t.Helper()
	raw, err := json.Marshal(body)
	testutil.MustNoErr(l.t, err, "a row body")
	row, err := json.Marshal(protocol.LogRow{ID: l.next, Kind: kind, Body: raw})
	testutil.MustNoErr(l.t, err, "a row")
	page := stationlog.DecodePage(l.station, protocol.LogPage{Era: 1, First: l.next, Rows: []json.RawMessage{row}})
	page.Persons, page.Absorbed = DeclarePersonsCountTx, RecordCatchUpAbsorbedTx
	res, err := l.db.ApplyLogPage(page, nil)
	testutil.MustNoErr(l.t, err, "apply the page")
	if res.Outcome != stationlog.Stored {
		l.t.Fatalf("row %d: %+v, want stored", l.next, res)
	}
	l.next++
}

// catchUp ships a catch-up draw of parts after a failed counter read, as the
// count rule decides it for a seat holding cart (0 for none) at 2,000: told
// stamp told, and the seat's told stamp before the stop toldBefore (nil: the
// Edge kept none).
func (l *catchUpLine) catchUp(cart, told int64, parts int, toldBefore *int64) {
	l.t.Helper()
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume, Pack: 2000},
		Part: "P-CU", Parts: parts, CartPresent: cart != 0, CartPart: "P-CU", CartPartRecorded: cart != 0, Count: 2000}
	body := map[string]any{"seat": 11, "node": "CU-SEAT", "rule": protocol.CountRuleVersion, "in": in,
		"out": protocol.Stroke(in), "cart": cart, "told": told, "catch_up": "read_failed"}
	if toldBefore != nil {
		body["told_before"] = *toldBefore
	}
	l.ship("draw", body)
}

// doubt is the doubt list's rows for carts, "label reason parts", in its
// order: by the node each stands at, then label. One whose two counts differ
// reads "label reason stored against folded".
func (l *catchUpLine) doubt(carts ...int64) []string {
	l.t.Helper()
	v, err := NewInventoryService(l.db).Loop(context.Background(), time.Now(), 30*time.Minute, testMarks)
	testutil.MustNoErr(l.t, err, "loop")
	got := []string{}
	for _, d := range v.Doubt {
		switch {
		case !slices.Contains(carts, d.BinID):
		case d.Reason == DoubtCountsApart:
			got = append(got, fmt.Sprintf("%s %s %d against %d", d.Label, d.Reason, d.UOP, *d.Count))
		default:
			got = append(got, fmt.Sprintf("%s %s %d", d.Label, d.Reason, d.Parts))
		}
	}
	return got
}

// told ships the station's next row: the seat told stamp, a landing of cart.
func (l *catchUpLine) told(stamp, cart int64) {
	l.t.Helper()
	l.ship(stationlog.KindTold, map[string]any{"word": "landing", "node": "CU-SEAT", "stamp": stamp, "cart": cart})
}

// release releases cart from the seat at the station's next row, as dispatch
// does (Dispatcher.syncManifestForRelease): the count typed against the
// station's own number (an override row where they differ), then the count
// declared at the RELEASE's row, which ships after; a count of 0 releases it
// empty.
func (l *catchUpLine) release(cart int64, count, own int) {
	l.t.Helper()
	order := createTestOrder(l.t, l.db, l.seat)
	claimBinForTest(l.t, l.db, cart, order.ID)
	kind := protocol.DispositionReleasePartial
	if count == 0 {
		kind = protocol.DispositionReleaseEmpty
	}
	manifest := NewBinManifestService(l.db, EpochAnnounce{})
	testutil.MustNoErr(l.t, manifest.AuditReleaseOverride(cart, order.ID,
		&protocol.UOPDisposition{Kind: kind, Count: count, CountSuggested: &own}, "operator"), "the override's audit")
	testutil.MustNoErr(l.t, manifest.SyncOrClearForReleasedFenced(cart, order.ID, &count, kind, "operator",
		&ReleaseFence{Station: l.station, Log: &LogAnchor{Station: l.station, Era: 1, ID: l.next}}), "the release")
	l.ship(stationlog.KindRelease, map[string]any{"seat": 11, "node": "CU-SEAT", "cart": cart, "count": count})
}

// TestDoubt_AFlaggedCatchUpListsItsParts: B lands at the seat after two swaps
// there while the station's counter was not read (X left, A came and went,
// then B), and the catch-up draw that read the stop's 1,024 parts charged B
// on the Edge. Whose parts they are is not known (two arrivals in its
// stretch), so the draw is flagged and moves no count, and the doubt line
// lists every bin at the seat across the stretch with the parts: 1,024, then
// 1,025 and 1,032 after flagged catch-ups of 1 and 7 more. Re-based in the
// final-fixes brief's step 5: B alone, as parts not placed, before it.
func TestDoubt_AFlaggedCatchUpListsItsParts(t *testing.T) {
	t.Parallel()
	l := newCatchUpLine(t, "edge-doubt-parts.line")
	x, a, b := l.cart("CU-X", 2000), l.cart("CU-A", 2000), l.cart("CU-B", 2000)
	l.arrive(100, x, "arrival")
	l.leave(101, x, "lift")
	l.arrive(102, a, "arrival")
	l.leave(103, a, "lift")
	l.arrive(104, b, "arrival")
	before := int64(100)
	for _, c := range []struct {
		parts int
		want  string
	}{{1024, "CU-B late_on_none 1024; CU-A late_on_none 1024; CU-X late_on_none 1024"},
		{1, "CU-B late_on_none 1025; CU-A late_on_none 1025; CU-X late_on_none 1025"},
		{7, "CU-B late_on_none 1032; CU-A late_on_none 1032; CU-X late_on_none 1032"}} {
		l.catchUp(b, 104, c.parts, &before)
		if got := l.doubt(x, a, b); strings.Join(got, "; ") != c.want {
			t.Fatalf("after a flagged catch-up of %d: the doubt line names %q, want %q", c.parts, got, c.want)
		}
	}
}

// TestDoubt_ACatchUpListsItsBinsUntilEachIsCountedOrConfirmed: X stands at the
// seat (told 100) when the counter stops being read; X leaves and C arrives
// (101, 102), and the catch-up of 1,024 parts is charged to C, the one
// arrival. The doubt line lists C (read late put on this bin) and X (left
// while not read), until each is counted. X is not listed where a person
// confirmed its count in the stretch: released empty, or at a count typed in
// place of the station's own (the override row); released at the station's
// own number, it is. A flagged catch-up lists each bin at the seat across its
// stretch but one cleared in it. The list moves no finder.
func TestDoubt_ACatchUpListsItsBinsUntilEachIsCountedOrConfirmed(t *testing.T) {
	t.Parallel()
	before := int64(100)
	swap := func(name string, release func(l *catchUpLine, x int64)) (*catchUpLine, int64, int64) {
		l := newCatchUpLine(t, "edge-doubt-"+name+".line")
		x, c := l.cart("CU-X", 2000), l.cart("CU-C", 2000)
		l.arrive(100, x, "arrival")
		l.told(100, x)
		if release != nil {
			release(l, x)
		}
		l.leave(101, x, "lift")
		l.arrive(102, c, "arrival")
		return l, x, c
	}
	for _, c := range []struct {
		name    string
		release func(l *catchUpLine, x int64)
		want    string
	}{
		{"own-number", func(l *catchUpLine, x int64) { l.release(x, 976, 976) },
			"CU-C late_on_bin 1024; CU-X left_unread 1024"},
		{"empty", func(l *catchUpLine, x int64) { l.release(x, 0, 976) }, "CU-C late_on_bin 1024"},
		{"typed", func(l *catchUpLine, x int64) { l.release(x, 600, 976) }, "CU-C late_on_bin 1024"},
	} {
		l, x, cart := swap(c.name, c.release)
		l.catchUp(x, 100, 1024, &before)
		if got := l.doubt(x, cart); strings.Join(got, "; ") != c.want {
			t.Errorf("X released (%s) before it left: the doubt line names %q, want %q", c.name, got, c.want)
		}
	}

	l, x, c := swap("gone", nil)
	found, err := l.db.FindSourceBinFIFO("P-CU", 0)
	testutil.MustNoErr(t, err, "the finder before the catch-up")
	l.catchUp(x, 100, 1024, &before)
	if got, want := l.doubt(x, c), "CU-C late_on_bin 1024; CU-X left_unread 1024"; strings.Join(got, "; ") != want {
		t.Fatalf("X gone with no release: the doubt line names %q, want %q", got, want)
	}
	again, err := l.db.FindSourceBinFIFO("P-CU", 0)
	testutil.MustNoErr(t, err, "the finder beside the doubt line")
	if found.ID != x || again.ID != found.ID {
		t.Errorf("the finder found bin %d, then %d beside the doubt line; want X (%d) both times", found.ID, again.ID, x)
	}
	bin := func(id int64) *bins.Bin {
		b, err := l.db.GetBin(id)
		testutil.MustNoErr(t, err, "read a bin")
		return b
	}
	_, err = newBinSvc(l.db).RecordCount(bin(c), 900, "counter")
	testutil.MustNoErr(t, err, "count C")
	if got, want := l.doubt(x, c), "CU-X left_unread 1024"; strings.Join(got, "; ") != want {
		t.Errorf("after a person counts C: the doubt line names %q, want %q", got, want)
	}
	_, err = newBinSvc(l.db).RecordCount(bin(x), 2000, "counter")
	testutil.MustNoErr(t, err, "count X")
	if got := l.doubt(x, c); len(got) != 0 {
		t.Errorf("after a person counts X: the doubt line names %q, want none", got)
	}

	f := newCatchUpLine(t, "edge-doubt-flagged.line")
	x, a, b := f.cart("CU-X", 2000), f.cart("CU-A", 2000), f.cart("CU-B", 2000)
	f.arrive(100, x, "arrival")
	f.told(100, x)
	f.release(x, 0, 976)
	f.leave(101, x, "lift")
	f.arrive(102, a, "arrival")
	f.leave(103, a, "lift")
	f.arrive(104, b, "arrival")
	f.catchUp(b, 104, 1024, &before)
	if got, want := f.doubt(x, a, b), "CU-B late_on_none 1024; CU-A late_on_none 1024"; strings.Join(got, "; ") != want {
		t.Errorf("a flagged catch-up, X cleared in its stretch: the doubt line names %q, want %q", got, want)
	}
}

// catchUpFrom is catchUp's draw carrying the seat's cart (0 for none) and its
// count when the stop began, as the Edge sends them (cart_before,
// count_before).
func (l *catchUpLine) catchUpFrom(cart, told int64, parts int, toldBefore, cartBefore int64, countBefore int) {
	l.t.Helper()
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume, Pack: 2000},
		Part: "P-CU", Parts: parts, CartPresent: cart != 0, CartPart: "P-CU", CartPartRecorded: cart != 0, Count: 1000}
	l.ship("draw", map[string]any{"seat": 11, "node": "CU-SEAT", "rule": protocol.CountRuleVersion, "in": in,
		"out": protocol.Stroke(in), "cart": cart, "told": told, "catch_up": "read_failed", "told_before": toldBefore,
		"cart_before": cartBefore, "count_before": countBefore})
}

// TestDoubt_ASplitAPersonConfirmedListsNeitherBin: X stands at the seat with
// 400 (told 100) when the counter stops being read, is released in the
// stretch and leaves, and C arrives; the catch-up of 1,000 parts, carrying X
// and its 400, is split. Where a person confirmed X's count (empty, under its
// count with a lump of 300, typed) neither bin is listed. At the station's
// own number, or gone with no release, C (charged the lump) and X are listed.
// A release whose message reaches Core after the page lists C with the 600 it
// was charged until Core takes it. The final-fixes brief's step 7: step 5
// listed C in every case, with the lump.
func TestDoubt_ASplitAPersonConfirmedListsNeitherBin(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		release func(l *catchUpLine, x int64)
		lump    int
		want    string
	}{
		{"empty", func(l *catchUpLine, x int64) { l.release(x, 0, 400) }, 1000, ""},
		{"under-count", func(l *catchUpLine, x int64) { l.release(x, 0, 400) }, 300, ""},
		{"typed", func(l *catchUpLine, x int64) { l.release(x, 150, 400) }, 1000, ""},
		{"own-number", func(l *catchUpLine, x int64) { l.release(x, 400, 400) }, 1000,
			"CU-C late_on_bin 1000; CU-X left_unread 1000"},
		{"gone", nil, 1000, "CU-C late_on_bin 1000; CU-X left_unread 1000"},
	} {
		l := newCatchUpLine(t, "edge-split-doubt-"+c.name+".line")
		x, cart := l.cart("CU-X", 400), l.cart("CU-C", 1000)
		l.arrive(100, x, "arrival")
		l.told(100, x)
		if c.release != nil {
			c.release(l, x)
		}
		l.leave(101, x, "lift")
		l.arrive(102, cart, "arrival")
		l.catchUpFrom(cart, 102, c.lump, 100, x, 400)
		if got := l.doubt(x, cart); strings.Join(got, "; ") != c.want {
			t.Errorf("X released (%s), a lump of %d: the doubt line names %q, want %q", c.name, c.lump, got, c.want)
		}
	}

	l := newCatchUpLine(t, "edge-split-doubt-late.line")
	x, cart := l.cart("CU-X", 400), l.cart("CU-C", 1000)
	l.arrive(100, x, "arrival")
	l.told(100, x)
	row := l.next
	l.ship(stationlog.KindRelease, map[string]any{"seat": 11, "node": "CU-SEAT", "cart": x, "count": 0})
	l.leave(101, x, "lift")
	l.arrive(102, cart, "arrival")
	l.catchUpFrom(cart, 102, 1000, 100, x, 400)
	if got, want := l.doubt(x, cart), "CU-C late_on_bin 600; CU-X left_unread 1000"; strings.Join(got, "; ") != want {
		t.Errorf("X released empty, Core not yet told: the doubt line names %q, want %q", got, want)
	}
	order := createTestOrder(t, l.db, l.seat)
	claimBinForTest(t, l.db, x, order.ID)
	zero, own := 0, 400
	manifest := NewBinManifestService(l.db, EpochAnnounce{})
	testutil.MustNoErr(t, manifest.AuditReleaseOverride(x, order.ID, &protocol.UOPDisposition{
		Kind: protocol.DispositionReleaseEmpty, CountSuggested: &own}, "operator"), "the override's audit")
	testutil.MustNoErr(t, manifest.SyncOrClearForReleasedFenced(x, order.ID, &zero, protocol.DispositionReleaseEmpty,
		"operator", &ReleaseFence{Station: l.station, Log: &LogAnchor{Station: l.station, Era: 1, ID: row}}),
		"the release, after the page")
	if got := l.doubt(x, cart); len(got) != 0 {
		t.Errorf("X released empty, Core told after the page: the doubt line names %q, want none", got)
	}
}

// absorbed is the records on cart of what a catch-up's split took as used from
// it, "parts|release row|charged to|rest", newest first.
func (l *catchUpLine) absorbed(cart int64) []string {
	l.t.Helper()
	rows, err := audit.ListBinUOPByBin(l.db.DB, cart, 100, 0)
	testutil.MustNoErr(l.t, err, "the cart's timeline")
	got := []string{}
	for _, r := range rows {
		if r.Op != audit.OpCatchUpAbsorbed || r.Metadata == nil {
			continue
		}
		var m map[string]any
		testutil.MustNoErr(l.t, json.Unmarshal([]byte(*r.Metadata), &m), "the record's metadata")
		got = append(got, fmt.Sprintf("%v|%v|%v|%v", m["parts"], m["release_row"], m["charged_to"], m["rest"]))
	}
	return got
}

// missing is the discrepancy list's rows for cart (audit.ListBinUOPDiscrepancies,
// the API's reader), "op before->after".
func (l *catchUpLine) missing(cart int64) []string {
	l.t.Helper()
	rows, err := audit.ListBinUOPDiscrepancies(l.db.DB, 500, 0)
	testutil.MustNoErr(l.t, err, "the discrepancy list")
	got := []string{}
	for _, r := range rows {
		if r.BinID == cart && r.BeforeUOP != nil && r.AfterUOP != nil {
			got = append(got, fmt.Sprintf("%s %d->%d", r.Op, *r.BeforeUOP, *r.AfterUOP))
		}
	}
	return got
}

// TestSplit_ABinReleasedEmptyAndLiftedWithNothingArrivedIsNotMissing: X stands
// at the seat with 400 (told 100) when the counter stops being read; a person
// releases X empty in the stretch, and X is lifted (101, the seat told) with
// nothing come since. The catch-up of 1,000 parts read late carries X and its
// 400. X's end took the 400 off: one record of 400 on X, naming the release's
// row, the rest, 600, on no bin; the discrepancy list does not call the 400
// missing, and no bin is listed. Before the split was one step for every
// verdict, nothing was recorded and the list showed X released empty, 400 to 0.
func TestSplit_ABinReleasedEmptyAndLiftedWithNothingArrivedIsNotMissing(t *testing.T) {
	t.Parallel()
	l := newCatchUpLine(t, "edge-split-nothing-came.line")
	x := l.cart("CU-X", 400)
	l.arrive(100, x, "arrival")
	l.told(100, x)
	release := l.next
	l.release(x, 0, 400)
	l.leave(101, x, "lift")
	l.ship(stationlog.KindTold, map[string]any{"word": "pickup", "node": "CU-SEAT", "stamp": 101, "cart": 0})
	l.catchUpFrom(0, 101, 1000, 100, x, 400)
	if got, want := l.absorbed(x), []string{fmt.Sprintf("400|%d|0|600", release)}; strings.Join(got, "; ") !=
		strings.Join(want, "; ") {
		t.Errorf("X's records of what the split took: %q, want %q", got, want)
	}
	if got := l.missing(x); len(got) != 0 {
		t.Errorf("the discrepancy list shows X as %q, want nothing missing: its end took the 400 off", got)
	}
	if got := l.doubt(x); len(got) != 0 {
		t.Errorf("the doubt line names %q, want none", got)
	}
}

// TestSplit_ABinNoRobotLandedKeepsItsCountAndTheRestGoesOnNoBin: X stands at
// the seat with 400 (told 100) when the counter stops being read, is released
// empty in the stretch and lifted, and C, with 1,000, is the one arrival
// after it: set there by a person on the bins page (hand_move), or made at
// the seat (create). The catch-up of 1,000 parts read late carries X and its
// 400. X's end took the 400 off, recorded once; no robot landed C, so C keeps
// its 1,000 and the rest, 600, goes on no bin, listed on C as read late put
// on no bin. The robot test reads no role, so no produce twin.
func TestSplit_ABinNoRobotLandedKeepsItsCountAndTheRestGoesOnNoBin(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"hand_move", "create"} {
		l := newCatchUpLine(t, "edge-split-no-robot-"+source+".line")
		x, c := l.cart("CU-X", 400), l.cart("CU-C", 1000)
		l.arrive(100, x, "arrival")
		l.told(100, x)
		release := l.next
		l.release(x, 0, 400)
		l.leave(101, x, "lift")
		l.arrive(102, c, source)
		l.catchUpFrom(c, 102, 1000, 100, x, 400)
		if got, want := l.absorbed(x), []string{fmt.Sprintf("400|%d|0|600", release)}; strings.Join(got, "; ") !=
			strings.Join(want, "; ") {
			t.Errorf("C placed by %s: X's records of what the split took: %q, want %q", source, got, want)
		}
		f, err := stationlog.Fold(l.db.DB, c)
		testutil.MustNoErr(t, err, "fold C")
		if f.Count != 1000 {
			t.Errorf("C placed by %s: C counts %d, want its 1000: no robot landed it", source, f.Count)
		}
		if got, want := l.doubt(x, c), "CU-C late_on_none 600"; strings.Join(got, "; ") != want {
			t.Errorf("C placed by %s: the doubt line names %q, want %q", source, got, want)
		}
		if got := l.missing(x); len(got) != 0 {
			t.Errorf("C placed by %s: the discrepancy list shows X as %q, want nothing missing", source, got)
		}
	}
}

// materialRelease releases cart from the seat on the Material page at the
// station's next row, as the Edge and dispatch do (engine materialCount,
// Dispatcher.syncManifestForRelease): the count a person typed, declared at
// the person's count row the move names, which ships after; 0 releases it
// empty.
func (l *catchUpLine) materialRelease(cart int64, count int) {
	l.t.Helper()
	order := createTestOrder(l.t, l.db, l.seat)
	claimBinForTest(l.t, l.db, cart, order.ID)
	kind := protocol.DispositionReleasePartial
	if count == 0 {
		kind = protocol.DispositionReleaseEmpty
	}
	testutil.MustNoErr(l.t, NewBinManifestService(l.db, EpochAnnounce{}).SyncOrClearForReleasedFenced(cart, order.ID,
		&count, kind, "operator", &ReleaseFence{Station: l.station, Log: &LogAnchor{Station: l.station, Era: 1,
			ID: l.next}}), "the release")
	l.ship(stationlog.KindCount, map[string]any{"seat": 11, "cart": cart, "gen": 1, "count": count,
		"reason": "material_page", "by": "operator"})
}

// TestSplit_AMaterialPageReleaseIsTheOldBinsEnd: X stands at the seat with 400
// (told 100) when the counter stops being read; a person releases it on the
// Material page at 0 in the stretch (a person's count row, no RELEASE row),
// X is lifted and C, which a robot landed, is the one arrival. The catch-up
// of 1,000 parts read late carries X and its 400. X's end is the person's
// count: 400 recorded on X at that row, C charged the rest, 600, and neither
// bin listed. Before, the split read RELEASE rows alone: C took the 1,000 and
// was listed. Reading the end reads no role, so no produce twin.
func TestSplit_AMaterialPageReleaseIsTheOldBinsEnd(t *testing.T) {
	t.Parallel()
	l := newCatchUpLine(t, "edge-split-material.line")
	x, c := l.cart("CU-X", 400), l.cart("CU-C", 1000)
	l.arrive(100, x, "arrival")
	l.told(100, x)
	end := l.next
	l.materialRelease(x, 0)
	l.leave(101, x, "lift")
	l.arrive(102, c, "arrival")
	l.catchUpFrom(c, 102, 1000, 100, x, 400)
	if got, want := l.absorbed(x), []string{fmt.Sprintf("400|%d|%d|600", end, c)}; strings.Join(got, "; ") !=
		strings.Join(want, "; ") {
		t.Errorf("X's records of what the split took: %q, want %q", got, want)
	}
	f, err := stationlog.Fold(l.db.DB, c)
	testutil.MustNoErr(t, err, "fold C")
	if f.Count != 400 {
		t.Errorf("C counts %d, want 400: its 1,000 less the rest, 600", f.Count)
	}
	if got := l.doubt(x, c); len(got) != 0 {
		t.Errorf("the doubt line names %q, want none: a person confirmed X's end", got)
	}
	if got := l.missing(x); len(got) != 0 {
		t.Errorf("the discrepancy list shows X as %q, want nothing missing", got)
	}
}

// TestSplit_ABinReleasedEmptyWithNoNextBinLogsTheRestOnNoBin: X stands at the
// seat with 400 (told 100) when the counter stops being read and a person
// releases it empty in the stretch; no next bin arrives, X still at the seat
// or lifted (101, the seat told). The catch-up of 1,000 parts read late
// carries X and its 400. Either way X's end took the 400 off, recorded once
// with the rest, 600, on no bin; the discrepancy list does not call the 400
// missing, X stays at 0 and no bin is listed. Lifted, the Lines table's parts
// with no bin read the rest, 600, not the lump; before, 1,000. At the seat,
// the node holds a cart, so the Lines table reads nothing, not the lump
// (NoCartSince).
func TestSplit_ABinReleasedEmptyWithNoNextBinLogsTheRestOnNoBin(t *testing.T) {
	t.Parallel()
	for _, lifted := range []bool{false, true} {
		l := newCatchUpLine(t, fmt.Sprintf("edge-split-no-next-%t.line", lifted))
		x := l.cart("CU-X", 400)
		l.arrive(100, x, "arrival")
		l.told(100, x)
		release, cart, told := l.next, x, int64(100)
		l.release(x, 0, 400)
		if lifted {
			l.leave(101, x, "lift")
			l.ship(stationlog.KindTold, map[string]any{"word": "pickup", "node": "CU-SEAT", "stamp": 101, "cart": 0})
			cart, told = 0, 101
		}
		l.catchUpFrom(cart, told, 1000, 100, x, 400)
		if got, want := l.absorbed(x), []string{fmt.Sprintf("400|%d|0|600", release)}; strings.Join(got, "; ") !=
			strings.Join(want, "; ") {
			t.Errorf("lifted %t: X's records of what the split took: %q, want %q", lifted, got, want)
		}
		if got := l.missing(x); len(got) != 0 {
			t.Errorf("lifted %t: the discrepancy list shows X as %q, want nothing missing", lifted, got)
		}
		f, err := stationlog.Fold(l.db.DB, x)
		testutil.MustNoErr(t, err, "fold X")
		if f.Count != 0 {
			t.Errorf("lifted %t: X counts %d, want 0: released empty", lifted, f.Count)
		}
		if got := l.doubt(x); len(got) != 0 {
			t.Errorf("lifted %t: the doubt line names %q, want none", lifted, got)
		}
		noCart, err := l.db.LoopNoCart([]stationlog.Seat{{Station: l.station, Node: "CU-SEAT"}})
		testutil.MustNoErr(t, err, "the Lines table's parts with no bin")
		want := 0
		if lifted {
			want = 600
		}
		if noCart["CU-SEAT"] != want {
			t.Errorf("lifted %t: the Lines table reads %d parts with no bin at the seat, want %d", lifted,
				noCart["CU-SEAT"], want)
		}
	}
}

// draw ships a plain draw of parts at the seat, which holds cart (0 for none)
// and was told stamp told last.
func (l *catchUpLine) draw(cart, told int64, parts int) {
	l.t.Helper()
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume, Pack: 2000},
		Part: "P-CU", Parts: parts, CartPresent: cart != 0, CartPart: "P-CU", CartPartRecorded: cart != 0, Count: 2000}
	l.ship("draw", map[string]any{"seat": 11, "node": "CU-SEAT", "rule": protocol.CountRuleVersion, "in": in,
		"out": protocol.Stroke(in), "cart": cart, "told": told})
}

// wants fails the test where the doubt list's rows for carts are not want.
func (l *catchUpLine) wants(when string, carts []int64, want ...string) {
	l.t.Helper()
	if got := l.doubt(carts...); strings.Join(got, "; ") != strings.Join(want, "; ") {
		l.t.Fatalf("%s: the doubt line names %q, want %q", when, got, want)
	}
}

// staleSeat is a line whose station still holds CU-A after Core lifted it
// (101) and set CU-B down at the seat (102): every draw on A is the table's
// row 4. Where emptied, A was released empty first, so it has no part.
func staleSeat(t *testing.T, station string, emptied bool) (l *catchUpLine, a, b int64) {
	t.Helper()
	l = newCatchUpLine(t, station)
	a, b = l.cart("CU-A", 2000), l.cart("CU-B", 2000)
	l.arrive(100, a, "arrival")
	l.told(100, a)
	if emptied {
		l.release(a, 0, 0)
	}
	l.leave(101, a, "lift")
	l.arrive(102, b, "arrival")
	return l, a, b
}

// TestDoubt_ASeatsPartsListOnTheBinCoreHoldsThere: the parts a station
// charged CU-A where Core held CU-B are on B's line, "parts not placed",
// added over two draws and over a disagreement that closed (a draw on B
// stood) and opened again; those charged A after Core lifted B (103) and set
// CU-C down (104) are on C's, and B keeps its own. A, released empty, gets no
// such line; with a part it keeps the line it had. The other lines are the
// seat's own (another_cart), as before. The read moves neither bin's fold nor
// its stored count.
func TestDoubt_ASeatsPartsListOnTheBinCoreHoldsThere(t *testing.T) {
	t.Parallel()
	l, a, b := staleSeat(t, "edge-seat-parts.line", true)
	both := []int64{a, b}
	l.draw(a, 102, 12)
	counts := func() string {
		t.Helper()
		out := ""
		for _, cart := range both {
			f, err := stationlog.Fold(l.db.DB, cart)
			testutil.MustNoErr(t, err, "fold")
			bin, err := l.db.GetBin(cart)
			testutil.MustNoErr(t, err, "read the bin")
			out += fmt.Sprintf("%s folds %d of %d rows, stores %d; ", bin.Label, f.Count, f.Rows, bin.UOPRemaining)
		}
		return out
	}
	before := counts()
	l.wants("12 parts drawn on A", both, "CU-A another_cart 0", "CU-B unplaced 12")
	if after := counts(); after != before {
		t.Errorf("after the page read: %s; before it: %s", after, before)
	}
	l.draw(a, 102, 3)
	l.wants("3 more", both, "CU-A another_cart 0", "CU-B unplaced 15")
	l.draw(b, 102, 1)
	l.wants("a draw on B stood", both, "CU-B unplaced 15")
	l.draw(a, 102, 5)
	l.wants("the disagreement opened again", both, "CU-A another_cart 0", "CU-B unplaced 20")
	c := l.cart("CU-C", 2000)
	l.leave(103, b, "lift")
	l.arrive(104, c, "arrival")
	l.draw(a, 104, 7)
	l.wants("C followed B", []int64{a, b, c}, "CU-A another_cart 0", "CU-C unplaced 7", "CU-B unplaced 20")

	l, a, b = staleSeat(t, "edge-seat-parts-kept.line", false)
	l.draw(a, 102, 12)
	l.wants("A has a part", []int64{a, b}, "CU-A another_cart 0", "CU-B unplaced 12", "CU-A unplaced 12")
}

// TestDoubt_ASeatsPartsListThroughAnUpgradePlacement: B stands at the seat by
// the upgrade's row (stamp 200), counted elsewhere at stamp 150, and the
// station was told 100 last. Its draw on A is after B's count: B's stay there
// began at 200, above the stamp the station was told.
func TestDoubt_ASeatsPartsListThroughAnUpgradePlacement(t *testing.T) {
	t.Parallel()
	l := newCatchUpLine(t, "edge-seat-parts-upgrade.line")
	a, b := l.cart("CU-A", 2000), l.cart("CU-B", 2000)
	_, err := l.db.Exec(`WITH stored AS (UPDATE bins SET uop_remaining = 1900 WHERE id = $1)
		INSERT INTO bin_declarations (bin_id, count, op, stamp) VALUES ($1, 1900, 'cycle_count', 150)`, b)
	testutil.MustNoErr(t, err, "B's count at 150")
	l.arrive(200, b, "upgrade")
	l.draw(a, 100, 12)
	l.wants("12 parts drawn on A", []int64{b}, "CU-B unplaced 12")
}

// TestDoubt_ASeatsPartsLeaveAtTheBinsNextCount: a count of B takes its line
// off. Counted at the station's row, a draw of an earlier row that reaches
// Core after the count does not bring the line back, and one of a later row
// is listed alone. Counted at Core where no station claims the node, a draw
// of the same stay does not bring it back, though the station was told a
// later stamp (A's lift, 103) than B's landing.
func TestDoubt_ASeatsPartsLeaveAtTheBinsNextCount(t *testing.T) {
	t.Parallel()
	l, a, b := staleSeat(t, "edge-seat-parts-count.line", true)
	l.draw(a, 102, 12)
	l.wants("12 parts drawn on A", []int64{b}, "CU-B unplaced 12")
	_, err := l.db.Exec(`WITH stored AS (UPDATE bins SET uop_remaining = 1900 WHERE id = $1)
		INSERT INTO bin_declarations (bin_id, count, op, station_uid, era, anchor, edge, stamp)
		VALUES ($1, 1900, 'cycle_count', $2, 1, $3, true, 102)`, b, l.station, l.next)
	testutil.MustNoErr(t, err, "B's count at the station's next row")
	l.wants("B counted", []int64{b})
	l.draw(a, 102, 4) // the count's own row: not after it
	l.wants("a draw at the count's row", []int64{b})
	l.draw(a, 102, 5)
	l.wants("a draw after the count's row", []int64{b}, "CU-B unplaced 5")

	l = newCatchUpLine(t, "edge-seat-parts-core-count.line")
	a, b = l.cart("CU-A", 2000), l.cart("CU-B", 2000)
	l.arrive(100, a, "arrival")
	l.arrive(102, b, "arrival")
	l.leave(103, a, "lift")
	l.draw(a, 103, 12)
	l.wants("12 parts drawn on A, told its lift", []int64{b}, "CU-B unplaced 12")
	counted, err := l.db.GetBin(b)
	testutil.MustNoErr(t, err, "read B")
	_, err = newBinSvc(l.db).RecordCount(counted, 1900, "counter")
	testutil.MustNoErr(t, err, "a person counts B at Core")
	l.wants("a person counted B", []int64{b})
	l.draw(a, 103, 2)
	l.wants("a draw of the same stay after the person's count", []int64{b})
}

// TestDoubt_ABinWhoseTwoCountsDifferIsListedUntilItsNextCount: four bins of
// 2,000 at no seat, and one at a seat drawn on by its station, each of whose
// stored counts something other than Core's doors changed: the doubt list names
// it with the stored count and the folded one, reading it changes neither, and
// the line leaves at the bin's next count, clear, load or release. With the two
// the same, through draws, counts and a release, it is named for nothing; an
// emptied bin is named as one with a part is.
func TestDoubt_ABinWhoseTwoCountsDifferIsListedUntilItsNextCount(t *testing.T) {
	t.Parallel()
	l := newCatchUpLine(t, "edge-counts-apart.line")
	manifest := NewBinManifestService(l.db, EpochAnnounce{})
	force := func(cart int64, n int) {
		t.Helper()
		_, err := l.db.Exec(`UPDATE bins SET uop_remaining = $2 WHERE id = $1`, cart, n)
		testutil.MustNoErr(t, err, "force the stored count")
	}
	for _, next := range []struct {
		name string
		do   func(cart int64) error
	}{
		{"count", func(cart int64) error {
			b, err := l.db.GetBin(cart)
			testutil.MustNoErr(t, err, "read the bin")
			_, err = newBinSvc(l.db).RecordCount(b, 1500, "counter")
			return err
		}},
		{"clear", func(cart int64) error {
			_, err := manifest.ClearForReuse(cart, nil, protocol.DeclaredByPerson)
			return err
		}},
		{"load", func(cart int64) error {
			n := int64(1200)
			_, _, err := manifest.ReplaceAtLine(cart, `{"items":[]}`, "P-CU", &n, nil, Beside{})
			return err
		}},
		{"release", func(cart int64) error {
			n, order := 700, createTestOrder(t, l.db, l.storage)
			claimBinForTest(t, l.db, cart, order.ID)
			return manifest.SyncOrClearForReleased(cart, order.ID, &n, protocol.DispositionReleasePartial, "operator")
		}},
	} {
		cart := l.cart("CU-"+next.name, 2000)
		l.wants(next.name+": the two the same", []int64{cart})
		force(cart, 480)
		named := fmt.Sprintf("CU-%s counts_apart 480 against 2000", next.name)
		l.wants(next.name+": the two apart", []int64{cart}, named)
		l.wants(next.name+": read again", []int64{cart}, named)
		testutil.MustNoErr(t, next.do(cart), "the bin's "+next.name)
		l.wants("after the bin's "+next.name, []int64{cart})
	}

	a := l.cart("CU-A", 2000)
	l.arrive(100, a, "arrival")
	l.told(100, a)
	l.draw(a, 100, 12)
	l.wants("12 parts drawn on A", []int64{a})
	force(a, 2000)
	l.wants("A's stored count lost the draw", []int64{a}, "CU-A counts_apart 2000 against 1988")
	l.draw(a, 100, 5)
	l.wants("5 more", []int64{a}, "CU-A counts_apart 1995 against 1983")
	l.release(a, 0, 1983)
	l.wants("A released empty", []int64{a})
	force(a, 3)
	l.wants("the emptied A apart", []int64{a}, "CU-A counts_apart 3 against 0")
}

// TestDoubt_ASeatWhereCoreHeldNoBinListsNoParts: Core lifted A, released
// empty, and nothing stands at the seat, so the draws on A name no bin Core
// held: the line is the seat's own alone. Nor do draws on A, emptied, where
// both moves are above what the station was told (the table's row 8) list
// either bin. A bin deleted while its seat's parts are listed leaves the list,
// and the page still reads; so does a page over an empty database.
func TestDoubt_ASeatWhereCoreHeldNoBinListsNoParts(t *testing.T) {
	t.Parallel()
	v, err := NewInventoryService(testDB(t)).Loop(context.Background(), time.Now(), 30*time.Minute, testMarks)
	testutil.MustNoErr(t, err, "an empty database")
	if len(v.Doubt) != 0 {
		t.Errorf("an empty database: the doubt line reads %+v, want none", v.Doubt)
	}

	l := newCatchUpLine(t, "edge-seat-parts-none.line")
	a, b := l.cart("CU-A", 2000), l.cart("CU-B", 2000)
	l.arrive(100, a, "arrival")
	l.told(100, a)
	l.release(a, 0, 0)
	l.leave(101, a, "lift")
	l.draw(a, 101, 12)
	l.wants("Core holds no bin there", []int64{a, b}, "CU-A no_cart_here 0")

	l, a, b = staleSeat(t, "edge-seat-parts-row8.line", true)
	l.draw(a, 100, 12)
	l.wants("both moves above the told stamp", []int64{a, b})

	l, a, b = staleSeat(t, "edge-seat-parts-deleted.line", true)
	l.draw(a, 102, 12)
	l.wants("12 parts drawn on A", []int64{b}, "CU-B unplaced 12")
	_, err = l.db.Exec(`DELETE FROM bins WHERE id = $1`, b)
	testutil.MustNoErr(t, err, "delete B")
	l.wants("B deleted", []int64{b})
}

// seatPartsDown is Core's store with the seats' parts read failing.
type seatPartsDown struct{ *store.DB }

func (seatPartsDown) LoopSeatParts() (map[int64]int, error) {
	return nil, errors.New("the read failed")
}

// TestDoubt_AFailedReadOfTheSeatsPartsKeepsThePage: the page reads without
// the seats' parts when their read fails, its other rows as they were.
func TestDoubt_AFailedReadOfTheSeatsPartsKeepsThePage(t *testing.T) {
	t.Parallel()
	l, a, b := staleSeat(t, "edge-seat-parts-down.line", true)
	l.draw(a, 102, 12)
	v, err := NewInventoryService(seatPartsDown{l.db}).Loop(context.Background(), time.Now(), 30*time.Minute, testMarks)
	testutil.MustNoErr(t, err, "the page with the seats' parts unread")
	if len(v.Doubt) != 1 || v.Doubt[0].BinID != a || v.Doubt[0].Reason != DoubtAnotherCart {
		t.Errorf("doubt %+v, want the seat's own line for A alone (B is bin %d)", v.Doubt, b)
	}
}
