package simulator

import (
	"sync"
	"testing"

	"shingocore/fleet"
)

type capturedBlock struct {
	orderID       int64
	vendorOrderID string
	blockID       string
	location      string
	binTask       string
}

// captureEmitter records block completions and order status changes for
// assertions.
type captureEmitter struct {
	mu       sync.Mutex
	blocks   []capturedBlock
	status   []string // "vendorOrderID:newState", in emit order
	assigned []string // "vendorOrderID:robotID", only for non-empty robot IDs
	events   []string // "block:blockID" and "status:vendorOrderID:newState", in emit order
}

func (c *captureEmitter) EmitOrderStatusChanged(_ int64, vendorOrderID, _, newStatus, robotID, _ string, _ *fleet.OrderSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status = append(c.status, vendorOrderID+":"+newStatus)
	c.events = append(c.events, "status:"+vendorOrderID+":"+newStatus)
	if robotID != "" {
		c.assigned = append(c.assigned, vendorOrderID+":"+robotID)
	}
}
func (c *captureEmitter) EmitGraceExpired(int64, string) {}
func (c *captureEmitter) EmitBlockCompleted(orderID int64, vendorOrderID, blockID, location, binTask string, _, _ int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.blocks = append(c.blocks, capturedBlock{orderID, vendorOrderID, blockID, location, binTask})
	c.events = append(c.events, "block:"+blockID)
}

type fixedResolver struct{ id int64 }

func (r fixedResolver) ResolveVendorOrderID(string) (int64, error) { return r.id, nil }

// TestCompleteBlockEmitsRoutableEvents: CompleteBlock emits one
// EmitBlockCompleted per block, carrying its binTask and location verbatim and
// the resolved Core order ID.
func TestCompleteBlockEmitsRoutableEvents(t *testing.T) {
	s := New()
	emitter := &captureEmitter{}
	s.InitTracker(emitter, fixedResolver{id: 42})

	vid := mkTransport(t, s, "o1") // JackLoad@A, JackUnload@B
	blocks := s.BlocksForOrder(vid)
	if len(blocks) != 2 {
		t.Fatalf("want 2 blocks, got %d", len(blocks))
	}
	for _, b := range blocks {
		if !s.CompleteBlock(vid, b.BlockID, b.Location, b.BinTask, 0, 0) {
			t.Fatalf("CompleteBlock returned false for %s", b.BlockID)
		}
	}

	if len(emitter.blocks) != 2 {
		t.Fatalf("want 2 block-completed events, got %d", len(emitter.blocks))
	}
	if emitter.blocks[0].binTask != "JackLoad" || emitter.blocks[1].binTask != "JackUnload" {
		t.Fatalf("binTask not carried through: %+v", emitter.blocks)
	}
	if emitter.blocks[0].location != "A" || emitter.blocks[1].location != "B" {
		t.Fatalf("location not carried through: %+v", emitter.blocks)
	}
	if emitter.blocks[0].orderID != 42 {
		t.Fatalf("order ID not resolved: got %d", emitter.blocks[0].orderID)
	}
	// Sanity: read by binTask, as the engine reads an order with no block
	// record, these are a pickup then a dropoff.
	if !looksPickup(emitter.blocks[0].binTask) || looksPickup(emitter.blocks[1].binTask) {
		t.Fatalf("binTask shapes wrong for routing: %+v", emitter.blocks)
	}
}

// looksPickup is the engine's legacyBlockAction reduced to the two binTasks
// these tests send (JackLoad → pickup, JackUnload → not).
func looksPickup(binTask string) bool {
	return binTask == "JackLoad"
}

func TestCompleteBlockNoEmitWithoutTracker(t *testing.T) {
	s := New()
	vid := mkTransport(t, s, "o1")
	if s.CompleteBlock(vid, "blk", "A", "JackLoad", 0, 0) {
		t.Fatal("CompleteBlock should be a no-op before InitTracker")
	}
}

func TestCompleteBlockUnknownOrder(t *testing.T) {
	s := New()
	s.InitTracker(&captureEmitter{}, fixedResolver{id: 1})
	if s.CompleteBlock("does-not-exist", "blk", "A", "JackLoad", 0, 0) {
		t.Fatal("CompleteBlock should be false for an unknown order")
	}
}
