package store

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store/processes"
)

// seedStagedPair is a node with two staged orders on it, linked as siblings
// when link is set, and both runtime order pointers nil, so ResolveSwapPair has
// the durable record to go on: each staged leg's own process_node_id and
// sibling_order_id, which no runtime-slot write can unlink.
func seedStagedPair(t *testing.T, prefix string, link bool) (db *DB, runtime *processes.RuntimeState, a, b int64) {
	t.Helper()
	db = coverageDB(t)
	processID, err := db.CreateProcess(prefix, "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: prefix + "-N", Code: prefix,
		Name: prefix, Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	if _, err := db.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	mk := func(uuid string) int64 {
		id, cerr := db.CreateOrder(uuid, protocol.OrderTypeComplex, &nodeID, false, 1,
			prefix+"-N", "", "", protocol.Height{}, false, "PART-X", "", "")
		if cerr != nil {
			t.Fatalf("create order %s: %v", uuid, cerr)
		}
		if uerr := db.UpdateOrderStatus(id, "staged"); uerr != nil {
			t.Fatalf("stage order %s: %v", uuid, uerr)
		}
		return id
	}
	a, b = mk(prefix+"-a"), mk(prefix+"-b")
	if link {
		testutil.MustNoErr(t, db.LinkOrderSiblings(a, b), "link siblings")
	}
	// Both runtime pointers nil.
	runtime, err = db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read runtime")
	return db, runtime, a, b
}

// TestResolveSwapPair_FindsThePairFromTheDurableRecord: with both runtime
// pointers nil and no task, the linked staged legs on the node resolve as the
// pair, the first staged leg as evac.
//
// Scar: ResolveSwapPair once anchored on the runtime row's two order pointers,
// which call sites wrote absolutely, each able to drop a live sibling it did
// not own; with both nil it fell to the task fallback and, with no task,
// errored.
func TestResolveSwapPair_FindsThePairFromTheDurableRecord(t *testing.T) {
	t.Parallel()
	db, runtime, a, b := seedStagedPair(t, "DURABLE", true)

	evacID, supplyID, err := ResolveSwapPair(db, runtime, nil)
	if err != nil {
		t.Fatalf("resolve with both runtime pointers nil: %v — the legs are staged on this node "+
			"and linked to each other; losing the runtime pointers must not lose the pair", err)
	}
	if evacID == nil || *evacID != a {
		t.Errorf("evac = %v, want %d (the first staged leg, matching the positional convention)", evacID, a)
	}
	if supplyID == nil || *supplyID != b {
		t.Errorf("supply = %v, want %d", supplyID, b)
	}
}

// TestResolveSwapPair_UnlinkedStagedOrdersAreNotAPair: two staged legs not
// linked to each other are not a pair. Guessing would be worse than the error:
// these callers release both halves together.
func TestResolveSwapPair_UnlinkedStagedOrdersAreNotAPair(t *testing.T) {
	t.Parallel()
	db, runtime, _, _ := seedStagedPair(t, "UNLINKED", false)

	if _, _, err := ResolveSwapPair(db, runtime, nil); err == nil {
		t.Fatal("two unlinked staged orders resolved as a pair. They are two single-leg flows " +
			"that happen to share a node, and releasing them together is not the same operation.")
	}
}

// TestResolveSwapPair_RuntimePointersStillLead: populated runtime pointers
// name the legs; the durable rung answers when they say nothing.
func TestResolveSwapPair_RuntimePointersStillLead(t *testing.T) {
	t.Parallel()
	db, runtime, a, b := seedStagedPair(t, "PTRLEAD", true)

	// Deliberately the other way round from the durable ordering.
	runtime.StagedOrderID = &b
	runtime.ActiveOrderID = &a

	evacID, supplyID, err := ResolveSwapPair(db, runtime, nil)
	testutil.MustNoErr(t, err, "resolve")
	if evacID == nil || *evacID != b || supplyID == nil || *supplyID != a {
		t.Errorf("evac/supply = %v/%v, want %d/%d — populated runtime pointers name the legs; "+
			"the durable rung only answers when they do not.", evacID, supplyID, b, a)
	}
}

// TestLinkOrderSiblings_AMissingOrderRefusesTheLink: a link to an order that
// is not there is refused, and the half that is there is left as it was: the
// two halves are one transaction.
func TestLinkOrderSiblings_AMissingOrderRefusesTheLink(t *testing.T) {
	t.Parallel()
	db, _, a, _ := seedStagedPair(t, "LINKMISS", false)
	missing := int64(1 << 40)

	if err := db.LinkOrderSiblings(a, missing); err == nil {
		t.Fatalf("linking order %d to order %d, which is not there, succeeded; want it refused", a, missing)
	}
	o, err := db.GetOrder(a)
	testutil.MustNoErr(t, err, "read order")
	if o.SiblingOrderID != nil {
		t.Errorf("order %d names sibling %d after a refused link; a refusal writes neither half", a, *o.SiblingOrderID)
	}
}

// TestLinkOrderSiblings_RelinkingThePairSucceeds: linking a pair that is
// already linked succeeds, and each half still names the other.
func TestLinkOrderSiblings_RelinkingThePairSucceeds(t *testing.T) {
	t.Parallel()
	db, _, a, b := seedStagedPair(t, "RELINK", true)

	testutil.MustNoErr(t, db.LinkOrderSiblings(a, b), "re-link the pair")
	for _, half := range [][2]int64{{a, b}, {b, a}} {
		o, err := db.GetOrder(half[0])
		testutil.MustNoErr(t, err, "read order")
		if o.SiblingOrderID == nil || *o.SiblingOrderID != half[1] {
			t.Errorf("order %d names sibling %v after a re-link, want %d", half[0], o.SiblingOrderID, half[1])
		}
	}
}
