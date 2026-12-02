//go:build docker

package dispatch

import (
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

// An order that names a node which is not there, and what the demand behind it
// is told, at compound.go's two node reads for a leg about to be dispatched
// (read_vs_missing_test.go pins plan.ConfigFailure's wording and the finder's
// arm). A failed leg fails the whole dig, which a retrieve waits behind, so
// the arm must be right both ways: terminal for a name that is not there, never
// terminal for a read that did not answer.

// legWithNodeNames builds a reshuffling parent with ONE pending leg carrying the
// given endpoint names, which is the state AdvanceCompoundOrder is entered in
// after a dig's children are written.
func legWithNodeNames(t *testing.T, db *store.DB, prefix, sourceNode, deliveryNode string) (parent, child *orders.Order) {
	t.Helper()
	parent = &orders.Order{
		EdgeUUID:   prefix + "-parent",
		StationUID: "line-1",
		OrderType:  OrderTypeRetrieve,
		Status:     StatusReshuffling,
		Quantity:   1,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create the dig parent")

	child = &orders.Order{
		EdgeUUID:      prefix + "-leg-1",
		StationUID:    parent.StationUID,
		OrderType:     OrderTypeMove,
		Status:        StatusPending,
		Quantity:      1,
		ParentOrderID: &parent.ID,
		Sequence:      1,
		SourceNode:    sourceNode,
		DeliveryNode:  deliveryNode,
	}
	testutil.MustNoErr(t, db.CreateOrder(child), "create the leg")
	return parent, child
}

// engineReDrive plays the engine's part after a leg the advance could not build:
// the leg's end went through the lifecycle's failure door (the emitter heard it,
// which a bare store write never was), and the engine's failure subscriber then
// closes the chapter and re-drives the parent (engine/wiring.go). This package
// has no engine, so the test makes the two calls the subscriber makes.
func engineReDrive(t *testing.T, d *Dispatcher, emitter *mockEmitter, parent, leg *orders.Order) {
	t.Helper()
	if !slices.ContainsFunc(emitter.failed, func(f emitFailed) bool { return f.orderID == leg.ID }) {
		t.Errorf("leg %d's failure was never emitted: its end reached no subscriber (emitted %v)",
			leg.ID, emitter.failed)
	}
	if d.HandleChildOrderFailure(parent.ID, leg.ID) {
		testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "the engine's re-drive")
	}
}

// TestCompoundLeg_SourceNodeDoesNotExist_TerminalWithTheConfigMessage is
// compound.go's first node read: the leg and its demand end, and error_detail
// carries the config message.
//
// MUTATION: replace dplan.ConfigFailure("source node", next.SourceNode) in
// compound.go with a bare string; the status assertions stay green and the
// error_detail assertions fire.
func TestCompoundLeg_SourceNodeDoesNotExist_TerminalWithTheConfigMessage(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, _ := testdb.SetupTestData(t, db)

	d, emitter := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	parent, child := legWithNodeNames(t, db, "LEGSRC", "SHUF-NOBODY-CONFIGURED", lineNode.Name)

	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "advance the compound")

	after, err := db.GetOrder(child.ID)
	testutil.MustNoErr(t, err, "read the leg back")
	if after.Status != protocol.StatusFailed {
		t.Fatalf("leg status = %q, want %q — the node is genuinely not there and no retry configures "+
			"one, so holding this leg parks the dig forever", after.Status, protocol.StatusFailed)
	}
	if after.VendorOrderID != "" {
		t.Errorf("the leg carries vendor order %q — a robot was sent to a node that does not exist",
			after.VendorOrderID)
	}
	for _, want := range []string{"config failure", "source node", "SHUF-NOBODY-CONFIGURED", "does not exist"} {
		if !strings.Contains(after.ErrorDetail, want) {
			t.Errorf("error_detail %q is missing %q — this is the sentence an operator gets for a "+
				"stopped dig, and it has to say whose problem it is and which node to go and add",
				after.ErrorDetail, want)
		}
	}

	engineReDrive(t, d, emitter, parent, child)

	// And the demand ends with it: a name nobody configured is a real fault,
	// and a dig left half-run in `reshuffling` with a dead leg is worse.
	parentAfter, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "read the parent back")
	if !protocol.IsTerminal(parentAfter.Status) {
		t.Errorf("parent is %q with a failed leg under it — the dig cannot finish and nothing will "+
			"come back to notice", parentAfter.Status)
	}
}

// TestCompoundLeg_DeliveryNodeDoesNotExist_TerminalWithTheConfigMessage is the
// second read, separate because the two arms are separate code differing in
// the one word an engineer navigates by.
//
// MUTATION: change compound.go's delivery arm to
// dplan.ConfigFailure("source node", next.DeliveryNode); only the "delivery
// node" assertion fires.
func TestCompoundLeg_DeliveryNodeDoesNotExist_TerminalWithTheConfigMessage(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, _, _ := testdb.SetupTestData(t, db)

	d, emitter := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	parent, child := legWithNodeNames(t, db, "LEGDST", storageNode.Name, "LINE-NOBODY-CONFIGURED")

	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "advance the compound")

	after, err := db.GetOrder(child.ID)
	testutil.MustNoErr(t, err, "read the leg back")
	if after.Status != protocol.StatusFailed {
		t.Fatalf("leg status = %q, want %q", after.Status, protocol.StatusFailed)
	}
	if after.VendorOrderID != "" {
		t.Errorf("the leg carries vendor order %q — a robot was sent to a node that does not exist",
			after.VendorOrderID)
	}
	for _, want := range []string{"config failure", "delivery node", "LINE-NOBODY-CONFIGURED", "does not exist"} {
		if !strings.Contains(after.ErrorDetail, want) {
			t.Errorf("error_detail %q is missing %q", after.ErrorDetail, want)
		}
	}
	if strings.Contains(after.ErrorDetail, "source node") {
		t.Errorf("error_detail %q blames the source end for a delivery-end fault; a leg has two "+
			"endpoints and the message is the only thing that says which one to look at",
			after.ErrorDetail)
	}

	engineReDrive(t, d, emitter, parent, child)
	parentAfter, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "read the parent back")
	if !protocol.IsTerminal(parentAfter.Status) {
		t.Errorf("parent is %q with a failed leg under it", parentAfter.Status)
	}
}

// TestCompoundLeg_UnreadableNode_HoldsTheLegInsteadOfFailingIt: a node read
// that does not answer holds the leg `pending` rather than failing it, since
// the terminal costs the whole dig and the retrieve behind it. The two
// dispositions are one `readFailed` call apart in the source.
//
// MUTATION: delete the `if readFailed(err)` block above compound.go's
// source-node read; the leg comes back `failed`.
func TestCompoundLeg_UnreadableNode_HoldsTheLegInsteadOfFailingIt(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, lineNode, _ := testdb.SetupTestData(t, db)

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	parent, child := legWithNodeNames(t, db, "LEGREAD", storageNode.Name, lineNode.Name)

	// Both endpoints are real; the database stops answering for nodes.
	heal := breakNodeReads(t, db)

	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "advance the compound during the outage")

	after, err := db.GetOrder(child.ID)
	testutil.MustNoErr(t, err, "read the leg back")
	if after.Status != protocol.StatusPending {
		t.Fatalf("leg status = %q, want %q — GetNextChildOrder selects `pending`, and a leg moved out "+
			"of it for an unanswered SELECT is a leg nothing comes back for", after.Status, protocol.StatusPending)
	}
	if after.QueueCause != string(CauseReadFailed) {
		t.Errorf("queue_cause = %q, want %q", after.QueueCause, CauseReadFailed)
	}
	parentDuring, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "read the parent back")
	if protocol.IsTerminal(parentDuring.Status) {
		t.Fatalf("parent is %q — the dig and the retrieve behind it died because a node read did not "+
			"answer for a node that is right there", parentDuring.Status)
	}

	// The hold has a releaser, and it is the ordinary one: the leg is still
	// `pending`, so the next redrive dispatches it with nothing reset.
	heal()
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "advance the compound after the outage")
	recovered, err := db.GetOrder(child.ID)
	testutil.MustNoErr(t, err, "read the leg back after the outage")
	if recovered.Status == protocol.StatusPending {
		t.Error("the leg is still pending after the read recovered — the hold has no releaser, which " +
			"makes it a stall wearing a queue reason")
	}
}
