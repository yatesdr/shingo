package store

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/store/stationlog"
)

// idle_rule_clocks_test.go — the two clocks the idle rule reads (v54), each
// stamped by an UPDATE that already ran, on the engine's clock.

// TestProductionCounter_TheCountedReadStampsTheLastPart: a read that counted
// parts moves last_part_at with last_poll_at; a read that counted none (a
// counter reset to 0, a first read) moves last_poll_at alone.
func TestProductionCounter_TheCountedReadStampsTheLastPart(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, err := db.CreateProcess("P", "", "PLC", "TAG", true)
	testutil.MustNoErr(t, err, "create a process on a counter")
	start := clock.Now().UTC().Truncate(time.Second)

	readProduction(t, db, production(t, db, pid), 10, start, false, stationlog.Ref{}) // a first read: no part
	if c := production(t, db, pid); c.LastPollAt == nil || c.LastPartAt != nil || c.LastCount != 10 {
		t.Fatalf("after a read with no part: last_poll_at %v, last_part_at %v; want set and nil", c.LastPollAt, c.LastPartAt)
	}
	part := start.Add(time.Minute)
	readProduction(t, db, production(t, db, pid), 12, part, true, stationlog.Ref{}) // two parts
	if c := production(t, db, pid); c.LastPartAt == nil || !c.LastPartAt.Equal(part) || !c.LastPollAt.Equal(part) {
		t.Fatalf("after a counted read: last_part_at %v, last_poll_at %v; want both at %v", c.LastPartAt, c.LastPollAt, part)
	}
	reset := part.Add(time.Hour)
	readProduction(t, db, production(t, db, pid), 0, reset, false, stationlog.Ref{}) // a reset to 0
	if c := production(t, db, pid); !c.LastPartAt.Equal(part) || !c.LastPollAt.Equal(reset) {
		t.Errorf("after a reset: last_part_at %v, last_poll_at %v; want the part clock unmoved, the poll clock moved", c.LastPartAt, c.LastPollAt)
	}
}

// TestOrders_TheStagedMirrorStampsWhenTheRobotParked: the staged write stamps
// staged_at with the engine's clock; a later status leaves it; staged again
// restamps it.
func TestOrders_TheStagedMirrorStampsWhenTheRobotParked(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	id, err := db.CreateOrder("staged-at", "complex", nil, false, 1, "ALN_1", "", "SM_1", protocol.Height{}, false, "P", "", "")
	testutil.MustNoErr(t, err, "create order")
	o, err := db.GetOrder(id)
	testutil.MustNoErr(t, err, "read the order")
	if o.StagedAt != nil {
		t.Fatalf("a new order carries staged_at %v, want nil", o.StagedAt)
	}

	testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(protocol.StatusStaged)), "stage")
	o, err = db.GetOrder(id)
	testutil.MustNoErr(t, err, "read the order")
	if o.StagedAt == nil || clock.Now().Sub(*o.StagedAt) > time.Minute || clock.Now().Sub(*o.StagedAt) < -time.Second {
		t.Fatalf("staged_at = %v after staging, want the engine's now", o.StagedAt)
	}
	_, err = db.DB.Exec(`UPDATE orders SET staged_at='2026-01-01 00:00:00' WHERE id=?`, id)
	testutil.MustNoErr(t, err, "age it")

	testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(protocol.StatusInTransit)), "move on")
	o, err = db.GetOrder(id)
	testutil.MustNoErr(t, err, "read the order")
	if o.StagedAt == nil || o.StagedAt.Year() != 2026 || o.StagedAt.Month() != time.January {
		t.Fatalf("staged_at = %v after in_transit, want it left", o.StagedAt)
	}
	testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(protocol.StatusStaged)), "stage again")
	o, err = db.GetOrder(id)
	testutil.MustNoErr(t, err, "read the order")
	if o.StagedAt == nil || clock.Now().Sub(*o.StagedAt) > time.Minute {
		t.Errorf("staged_at = %v after staging again, want restamped", o.StagedAt)
	}
}
