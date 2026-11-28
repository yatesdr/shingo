//go:build docker

package www

import (
	"net/http"
	"testing"

	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
)

// TestDirectSingleLegSwap_NamesTheProcessNode pins that a one-order swap
// (Sequential A/B's Order A here) carries the line as its process node, as the
// Edge sends every leg it builds: the park vectors' process_node is LINE on
// every case (shared/parkvectors, from the Edge's builders, whose callers pass
// claim.CoreNodeName), and the page sends their legs.
//
// FLIPPED 2026-11-28. This test pinned the blank, on the reasoning that the
// allocator reads legPlacesLineBin(steps, order.ProcessNode) to decide what an
// order whose source turned out empty means (with a process node, demand that
// waits for material; with none, moot work skipped) and that filling it in
// would re-home sequential and single-robot traffic. The blank was this
// page's alone: the Edge names the process node on these legs
// (shingo-edge/engine/swap_dispatch.go buildSwapDispatch, ProcessNode:
// claim.CoreNodeName; sent by orders/manager_create.go), so Core's answer for
// a plant's sequential and single-robot orders is the one with it. A page
// that leaves it blank tests a reading no plant order gets.
func TestDirectSingleLegSwap_NamesTheProcessNode(t *testing.T) {
	t.Parallel()
	sim := simulator.New()
	h, db := testHandlersWithSim(t, sim)
	sd := testdb.SetupStandardData(t, db)

	rec := postJSON(t, h.apiDirectComplexOrderSubmit, "/api/test-orders/direct/complex",
		map[string]any{
			"cycle_mode":           "sequential",
			"location":             sd.LineNode.Name,
			"outbound_destination": sd.StorageNode.Name,
			"payload_code":         sd.Payload.Code,
			"priority":             1,
		})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	rows, err := db.ListOrdersByStation("core-direct", 50)
	if err != nil {
		t.Fatalf("list direct orders: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d orders, want 1 — sequential is a single order", len(rows))
	}
	if rows[0].ProcessNode != sd.LineNode.Name {
		t.Errorf("process_node = %q, want %q, the line, as the Edge names it on every leg it builds",
			rows[0].ProcessNode, sd.LineNode.Name)
	}
}

// TestDirectTwoRobotSwap_LegsAreLinked pins that the engineers' page builds a
// swap PAIR rather than two unrelated orders that happen to be about the same
// node.
//
// Only the Edge ever set a sibling uuid. This page minted two complex orders
// and linked neither, which silently switched off every protection that keys
// off the pair: the starvation hold (so the removal leg pulls the line's bin
// with nothing committed to replace it — the ALN_003 strand), the peer-death
// unwind (one leg dies, the other keeps flying), and the cascade of a cancel
// to the partner.
//
// The process node matters just as much and is the easier half to forget:
// the hold reads the leg's role by comparing its steps against that node, and
// with it blank both role tests short-circuit to "not a swap leg" and the gate
// returns not-held no matter how well the pair is linked.
func TestDirectTwoRobotSwap_LegsAreLinked(t *testing.T) {
	t.Parallel()
	sim := simulator.New()
	h, db := testHandlersWithSim(t, sim)
	sd := testdb.SetupStandardData(t, db)
	// A staging of its own: a staging that is the source is a swap the page
	// does not send (buildPageSwap, oneNode).
	stage := &nodes.Node{Name: "LINKED-STAGE", Enabled: true}
	if err := db.CreateNode(stage); err != nil {
		t.Fatalf("create staging node: %v", err)
	}

	rec := postJSON(t, h.apiDirectComplexOrderSubmit, "/api/test-orders/direct/complex",
		map[string]any{
			"cycle_mode":           "two_robot",
			"location":             sd.LineNode.Name,
			"inbound_staging":      stage.Name,
			"inbound_source":       sd.StorageNode.Name,
			"outbound_destination": sd.StorageNode.Name,
			"payload_code":         sd.Payload.Code,
			"priority":             1,
		})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	rows, err := db.ListOrdersByStation("core-direct", 50)
	if err != nil {
		t.Fatalf("list direct orders: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d orders, want 2 (a supply leg and a removal leg)", len(rows))
	}

	a, b := rows[0], rows[1]
	if a.SiblingOrderUUID == "" && b.SiblingOrderUUID == "" {
		t.Fatal("neither leg names the other. An unlinked pair reads as two ordinary " +
			"complex orders, which turns off the starvation hold, the peer-death " +
			"unwind and the abandon cascade all at once.")
	}
	// Each leg names the other in its own request: both uuids are minted first.
	if a.SiblingOrderUUID != b.EdgeUUID {
		t.Errorf("leg %d points at %q, want %q", a.ID, a.SiblingOrderUUID, b.EdgeUUID)
	}
	if b.SiblingOrderUUID != a.EdgeUUID {
		t.Errorf("leg %d points at %q, want %q", b.ID, b.SiblingOrderUUID, a.EdgeUUID)
	}

	for _, o := range rows {
		if o.ProcessNode != sd.LineNode.Name {
			t.Errorf("leg %d process_node = %q, want %q — blank makes the hold "+
				"read the leg as 'not a swap leg' and pass it straight through",
				o.ID, o.ProcessNode, sd.LineNode.Name)
		}
	}
}
