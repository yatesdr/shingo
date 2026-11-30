//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// Which orders a station may command at all. The four handlers behind
// getOwnedOrder (HandleOrderRelease, HandleOrderCancel, HandleOrderReceipt,
// HandleOrderRedirect) refuse a station's command for a Core-created order:
// checkOwnership refuses any order with a ParentOrderID. A reshuffle leg
// inherits StationID from its parent and carries a Core-minted EdgeUUID
// (compound.go, legNeed), and CoreDataService.unlistedFor heals an Edge with
// every active order for its station (no parent_order_id filter), so a station holds rows
// for legs it never asked for. ParentOrderID, not station_id, is the test:
// station_id also addresses the status and attributes the demand.

// TestAuthority_StationCannotCancelAReshuffleLeg: a station's cancel of a leg
// is refused (cancel, because acceptance would unwind a reshuffle mid-dig).
// The test first shows the leg is reachable (a Core-role envelope cancels it),
// then that the station envelope does not: two envelopes, one order, one
// difference.
//
// MUTATION: remove the ParentOrderID arm from checkOwnership; the station
// cancel succeeds and the "still non-terminal" assertion fires.
func TestAuthority_StationCannotCancelAReshuffleLeg(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	sd := testdb.SetupStandardData(t, db)

	parent := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.StationUID = "line-1"
		o.Status = protocol.StatusReshuffling
	})
	leg := testdb.CreateOrder(t, db, func(o *orders.Order) {
		// Exactly what writeCompoundChildren writes: the parent's station,
		// a Core-minted edge uuid, a parent pointer.
		o.StationUID = parent.StationUID
		o.OrderType = OrderTypeMove
		o.Status = StatusPending
		o.ParentOrderID = &parent.ID
		o.Sequence = 1
		o.DeliveryNode = sd.LineNode.Name
	})

	// The station the leg claims to belong to sends a cancel.
	stationEnv := &protocol.Envelope{Src: protocol.Address{Role: protocol.RoleEdge, Station: parent.StationUID}}
	d.HandleOrderCancel(stationEnv, &protocol.OrderCancel{OrderUUID: leg.EdgeUUID, Reason: "operator cancel"})

	after, err := db.GetOrder(leg.ID)
	if err != nil {
		t.Fatalf("reload leg: %v", err)
	}
	if protocol.IsTerminal(after.Status) {
		t.Fatalf("a station cancelled a reshuffle leg (status %s). The leg is a STEP of a dig Core is "+
			"running; it inherits station_id from its parent (compound.go, legNeed) and the reconcile hands "+
			"the station a row for it, so the ownership check passes on an order the station never "+
			"asked for and cannot correctly reason about", after.Status)
	}

	// The leg is cancellable by Core, which owns it; otherwise the assertion
	// above would only prove the UUID does not resolve.
	coreEnv := &protocol.Envelope{Src: protocol.Address{Role: protocol.RoleCore, Station: "core"}}
	d.HandleOrderCancel(coreEnv, &protocol.OrderCancel{OrderUUID: leg.EdgeUUID, Reason: "core cancel"})

	final, err := db.GetOrder(leg.ID)
	if err != nil {
		t.Fatalf("reload leg after core cancel: %v", err)
	}
	if !protocol.IsTerminal(final.Status) {
		t.Fatalf("Core could not cancel the leg either (status %s) — the station arm above proves "+
			"nothing, because the handler never reached this order at all", final.Status)
	}
}

// TestAuthority_StationStillCommandsItsOwnOrder is the other half: the fence is
// scoped to Core-created orders, not to stations.
//
// MUTATION: drop the `order.ParentOrderID != nil` condition and refuse every
// non-Core envelope; the "must remain cancellable" assertion fires, since a
// fence that refuses everything looks correct in the test above.
func TestAuthority_StationStillCommandsItsOwnOrder(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	sd := testdb.SetupStandardData(t, db)

	own := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.StationUID = "line-1"
		o.Status = StatusPending
		o.DeliveryNode = sd.LineNode.Name
	})

	stationEnv := &protocol.Envelope{Src: protocol.Address{Role: protocol.RoleEdge, Station: own.StationUID}}
	d.HandleOrderCancel(stationEnv, &protocol.OrderCancel{OrderUUID: own.EdgeUUID, Reason: "operator cancel"})

	after, err := db.GetOrder(own.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !protocol.IsTerminal(after.Status) {
		t.Fatalf("a station could not cancel its OWN order (status %s) — the authority fence is scoped "+
			"to orders Core created (ParentOrderID != nil), not to stations", after.Status)
	}
}

// TestAuthority_ForeignStationStillRefused pins the check the new arm sits in front
// of, so a rewrite cannot drop it silently while the two tests above stay green.
//
// MUTATION: return true unconditionally for RoleEdge; this test fires (and so
// does the reshuffle-leg one, since that drops both arms). No mutation of the
// ParentOrderID arm alone touches this test.
func TestAuthority_ForeignStationStillRefused(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	sd := testdb.SetupStandardData(t, db)

	own := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.StationUID = "line-1"
		o.Status = StatusPending
		o.DeliveryNode = sd.LineNode.Name
	})

	foreignEnv := &protocol.Envelope{Src: protocol.Address{Role: protocol.RoleEdge, Station: "line-2"}}
	d.HandleOrderCancel(foreignEnv, &protocol.OrderCancel{OrderUUID: own.EdgeUUID, Reason: "wrong station"})

	after, err := db.GetOrder(own.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if protocol.IsTerminal(after.Status) {
		t.Fatalf("station line-2 cancelled line-1's order (status %s)", after.Status)
	}
}
