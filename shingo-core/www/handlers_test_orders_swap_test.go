//go:build docker

package www

import (
	"net/http"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
)

// TestDirectSingleLegSwap_NamesTheProcessNode pins that a one-order swap
// (Sequential A/B's Order A here) carries the line as its process node, as the
// Edge sends every leg it builds: the park vectors' process_node is LINE on
// every case (shared/parkvectors, from the Edge's builders, whose callers pass
// claim.CoreNodeName), and the page sends their legs. The allocator reads
// legPlacesLineBin(steps, order.ProcessNode) to decide what an order whose
// source turned out empty means (with a process node, demand that waits for
// material; with none, moot work skipped), so a page that left it blank would
// test a reading no plant order gets.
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
	testutil.MustNoErr(t, err, "list direct orders")
	if len(rows) != 1 {
		t.Fatalf("got %d orders, want 1 — sequential is a single order", len(rows))
	}
	if rows[0].ProcessNode != sd.LineNode.Name {
		t.Errorf("process_node = %q, want %q, the line, as the Edge names it on every leg it builds",
			rows[0].ProcessNode, sd.LineNode.Name)
	}
}

// TestDirectTwoRobotSwap_LegsAreLinked pins that the engineers' page builds a
// swap PAIR, siblings by uuid and each naming the process node, rather than two
// unrelated orders about the same node. Every protection that keys off the
// pair needs both: the starvation hold (else the removal leg pulls the line's
// bin with nothing committed to replace it), the peer-death unwind and the
// cascade of a cancel to the partner. The hold reads a leg's role by comparing
// its steps against the process node; with it blank, both role tests say "not
// a swap leg" and the gate returns not-held however the pair is linked.
//
// Scar: the page minted two complex orders and linked neither, and a removal
// leg stranded ALN_003's bin with nothing coming to replace it.
func TestDirectTwoRobotSwap_LegsAreLinked(t *testing.T) {
	t.Parallel()
	sim := simulator.New()
	h, db := testHandlersWithSim(t, sim)
	sd := testdb.SetupStandardData(t, db)
	// A staging of its own: a staging that is the source is a swap the page
	// does not send (buildPageSwap, oneNode).
	stage := &nodes.Node{Name: "LINKED-STAGE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(stage), "create staging node")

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
	testutil.MustNoErr(t, err, "list direct orders")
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
