package testdb

import (
	"errors"
	"testing"

	"shingo/protocol"
	"shingocore/fleet"
)

// TestMockBackend_ARepeatedBlockIDIsRefused: the mock fleet refuses a release
// naming a block id the order already holds, recording nothing of the call, as
// the simulator and the vendor do. A mock that took the repeat would let a
// dispatch test pass on a re-send that a real fleet refuses.
func TestMockBackend_ARepeatedBlockIDIsRefused(t *testing.T) {
	m := NewSuccessBackend()
	if _, err := m.CreateOrder(fleet.CreateOrderRequest{OrderID: "v", Blocks: []fleet.OrderBlock{
		{BlockID: "v-b1", Location: "A", BinTask: "JackLoad", Action: protocol.ActionPickup},
	}}); err != nil {
		t.Fatalf("create: %v", err)
	}
	seg := []fleet.OrderBlock{{BlockID: "v-b2", Location: "B", BinTask: "JackUnload", Action: protocol.ActionDropoff}}
	if err := m.ReleaseOrder("v", seg, false); err != nil {
		t.Fatalf("the first release: %v", err)
	}
	if err := m.ReleaseOrder("v", seg, true); err == nil {
		t.Fatal("a release repeating a block id the order holds must be refused")
	}
	if n := len(m.ReleaseCalls()); n != 1 {
		t.Fatalf("a refused release records nothing; release calls = %d, want 1", n)
	}
	head := []fleet.OrderBlock{{BlockID: "v-b1", Location: "A", BinTask: "JackLoad", Action: protocol.ActionPickup}}
	if err := m.ReleaseOrder("v", head, false); err == nil {
		t.Fatal("a release repeating a block id the create sent must be refused too")
	}
	if err := m.ReleaseOrder("v", seg, true); err == nil {
		t.Fatal("still refused")
	} else if ans, ok := fleet.AsHeld(err); !ok || ans.Held != fleet.HeldAll {
		t.Fatalf("the refusal answers through fleet.CompareHeld; got %v", err)
	}
}

// TestMockBackend_TheSettleKnobs: a seeded block is held; take-then-fail holds
// and records the segment and still errors; a failing read answers nothing.
func TestMockBackend_TheSettleKnobs(t *testing.T) {
	m := NewSuccessBackend()
	m.SeedHeldBlocks("v", fleet.OrderBlock{BlockID: "v-b2", Location: "OLD", BinTask: "JackUnload"})
	seg := []fleet.OrderBlock{{BlockID: "v-b2", Location: "B", BinTask: "JackUnload", Action: protocol.ActionDropoff}}
	if ans, _ := fleet.AsHeld(m.ReleaseOrder("v", seg, false)); ans.Held != fleet.HeldMismatch {
		t.Fatalf("a seeded block at another location is a mismatch; got %v", ans)
	}

	m.SetTakeThenFail(errors.New("timeout"))
	if err := m.ReleaseOrder("w", seg, false); err == nil {
		t.Fatal("take-then-fail must still error")
	}
	if n := len(m.ReleaseCalls()); n != 1 {
		t.Fatalf("take-then-fail records the release; release calls = %d", n)
	}
	held, err := m.HeldBlocks("w")
	if err != nil || len(held) != 1 || held[0].Location != "B" {
		t.Fatalf("take-then-fail holds the segment; got %+v, %v", held, err)
	}

	m.SetHeldReadError(errors.New("read timeout"))
	if _, err := m.HeldBlocks("w"); err == nil {
		t.Fatal("a failing read answers nothing")
	}
}
