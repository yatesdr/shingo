package engine

import (
	"encoding/json"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// idle_cancel_test.go — the one cancel rule (idle_cancel.go).

// idleLine is a counted line: process IDLE-PROC on counter PLC1/COUNT, read
// since boot, its last part ago before now, with one armed consume position
// at 0 (so the level pass asks whenever nothing holds it).
type idleLine struct {
	eng       *Engine
	db        *store.DB
	processID int64
	nodeID    int64
	styleID   int64
}

func newIdleLine(t *testing.T, ago time.Duration) *idleLine {
	t.Helper()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	procID, err := db.CreateProcess("IDLE-PROC", "", "PLC1", "COUNT", true)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: procID, CoreNodeName: "ALN_IDLE", Code: "I1", Name: "ALN_IDLE", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	styleID, err := db.CreateStyle("IDLE-STYLE", "", procID)
	testutil.MustNoErr(t, err, "create style")
	testutil.MustNoErr(t, db.SetActiveStyle(procID, &styleID), "set active style")
	claimID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "ALN_IDLE", Role: protocol.ClaimRoleConsume,
		SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PANEL-I",
		UOPCapacity: 40, ReorderPoint: 25, AutoReorder: domain.Ptr(true),
		InboundSource: "SYN_MARKET", OutboundDestination: "SYN_MARKET",
		InboundStaging: "SLN_I05", OutboundStaging: "SLN_I06",
	})
	testutil.MustNoErr(t, err, "upsert claim")
	_, err = db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")
	setLevel(t, db, nodeID, claimID, 0)
	l := &idleLine{eng: eng, db: db, processID: procID, nodeID: nodeID, styleID: styleID}
	l.lastPart(t, ago)
	eng.stationHealth.onRead("PLC1", "COUNT", "")
	bridgeCore(t, eng, headOccupancyStub(t, false).URL)
	holdPlaces(t, eng, everyAs(false))
	return l
}

// lastPart sets the line's last counted part ago before now (the engine's
// clock, as the poll stamps it): the hour's clock and the part clock both, as
// a read that counted parts writes them.
func (l *idleLine) lastPart(t *testing.T, ago time.Duration) {
	t.Helper()
	at := time.Now().Add(-ago).UTC().Format("2006-01-02 15:04:05")
	_, err := l.db.DB.Exec(`UPDATE line_counters SET last_poll_at=?, last_part_at=? WHERE plc_name='PLC1' AND tag_name='COUNT'`, at, at)
	testutil.MustNoErr(t, err, "set the last part")
}

// parkedAgo sets when the legs' robots parked (staged_at), ago before now.
func (l *idleLine) parkedAgo(t *testing.T, ago time.Duration, ids ...int64) {
	t.Helper()
	for _, id := range ids {
		_, err := l.db.DB.Exec(`UPDATE orders SET staged_at=? WHERE id=?`, time.Now().Add(-ago).UTC().Format("2006-01-02 15:04:05"), id)
		testutil.MustNoErr(t, err, "set when the robot parked")
	}
}

// leg is one order at the line's position, put in the shape a test names.
type leg struct {
	status   protocol.Status
	waitKind string
	steps    bool // an Edge-authored step plan (a plan-less staged leg is lane-held)
	core     bool // authored by Core
	released bool // a person's RELEASE is pressed for this wait (an intent on the row)
}

var parked = leg{status: protocol.StatusStaged, waitKind: protocol.WaitKindStation, steps: true}

// addLegs creates the legs at the position, linked as a pair when there are
// two, and returns their ids.
func (l *idleLine) addLegs(t *testing.T, legs ...leg) []int64 {
	t.Helper()
	var ids []int64
	for i, g := range legs {
		id, err := l.db.CreateOrder("idle-leg-"+string(rune('a'+i)), orders.TypeComplex, &l.nodeID, false, 1,
			"ALN_IDLE", "", "SYN_MARKET", protocol.Height{}, false, "PANEL-I", "", "")
		testutil.MustNoErr(t, err, "create a leg")
		steps, author, intent := "", "edge", ""
		if g.steps {
			steps = `[{"action":"wait","node":"ALN_IDLE"}]`
		}
		if g.core {
			author = "core"
		}
		if g.released {
			intent = `{"station_wait":1}`
		}
		_, err = l.db.DB.Exec(`UPDATE orders SET status=?, wait_kind=?, steps_json=?, authored_by=?, release_intent=? WHERE id=?`,
			string(g.status), g.waitKind, steps, author, intent, id)
		testutil.MustNoErr(t, err, "shape the leg")
		ids = append(ids, id)
	}
	if len(ids) == 2 {
		_, err := l.db.DB.Exec(`UPDATE orders SET sibling_order_id = CASE id WHEN ? THEN ? ELSE ? END WHERE id IN (?, ?)`,
			ids[0], ids[1], ids[0], ids[0], ids[1])
		testutil.MustNoErr(t, err, "link the pair")
	}
	return ids
}

func (l *idleLine) status(t *testing.T, id int64) protocol.Status {
	t.Helper()
	o, err := l.db.GetOrder(id)
	testutil.MustNoErr(t, err, "read the order")
	return o.Status
}

func (l *idleLine) hold(t *testing.T) domain.KeeperHold {
	t.Helper()
	rt, err := l.db.GetProcessNodeRuntime(l.nodeID)
	testutil.MustNoErr(t, err, "read the runtime row")
	return rt.AutoReorder.Held
}

// TestIdleCancel_TheHourSendsBackAParkedPairAndSwitchesOff: a line silent past
// its hour with both legs of a swap parked at a station wait. One demand pass
// cancels both with the rule's reason, sends Core a cancel that never expires
// for each, holds the position idle, and the same pass's level half asks for
// nothing though the position is armed at 0 with nothing coming.
func TestIdleCancel_TheHourSendsBackAParkedPairAndSwitchesOff(t *testing.T) {
	t.Parallel()
	l := newIdleLine(t, 61*time.Minute)
	ids := l.addLegs(t, parked, parked)

	l.eng.reconcileDemand()

	for _, id := range ids {
		if got := l.status(t, id); got != protocol.StatusCancelled {
			t.Errorf("order %d is %s after the idle hour, want cancelled", id, got)
		}
	}
	if got := l.hold(t); got != domain.HoldIdle {
		t.Errorf("the position holds %q, want idle", got)
	}
	if got := countOrders(t, l.db); got != 2 {
		t.Errorf("orders after the pass = %d, want 2: the level half re-asked at a position the rule held", got)
	}
	rows, err := l.db.DB.Query(`SELECT payload FROM outbox WHERE msg_type=?`, protocol.TypeOrderCancel)
	testutil.MustNoErr(t, err, "read the outbox")
	defer rows.Close()
	var sent int
	for rows.Next() {
		var raw []byte
		testutil.MustNoErr(t, rows.Scan(&raw), "scan a cancel")
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(raw, &env), "decode a cancel")
		var p protocol.OrderCancel
		testutil.MustNoErr(t, json.Unmarshal(env.Payload, &p), "decode its payload")
		if p.Reason != protocol.CancelReasonLineIdle || p.Actor != protocol.CancelActorEdge || !env.ExpiresAt.IsZero() {
			t.Errorf("cancel for %s: reason %q, actor %q, exp %v; want %q, the Edge's, no expiry",
				p.OrderUUID, p.Reason, p.Actor, env.ExpiresAt, protocol.CancelReasonLineIdle)
		}
		sent++
	}
	if sent != 2 {
		t.Errorf("Core was sent %d cancels, want 2", sent)
	}
}

// TestIdleCancel_WhatItLeavesAlone: the rule cancels nothing on a line that
// has counted within its hour, nor a group with a leg that is not a robot
// parked at a station wait on a row this Edge wrote, nor while it cannot trust
// the hour.
func TestIdleCancel_WhatItLeavesAlone(t *testing.T) {
	t.Parallel()
	moving := leg{status: protocol.StatusInTransit, steps: true}
	for _, tc := range []struct {
		name  string
		ago   time.Duration
		legs  []leg
		setup func(t *testing.T, l *idleLine)
	}{
		{name: "the line counted 59 minutes ago", ago: 59 * time.Minute, legs: []leg{parked, parked}},
		{name: "the partner is moving", ago: 2 * time.Hour, legs: []leg{parked, moving}},
		{name: "no robot has reached it", ago: 2 * time.Hour, legs: []leg{{status: protocol.StatusQueued, steps: true}}},
		{name: "a leg Core wrote", ago: 2 * time.Hour, legs: []leg{parked, {status: protocol.StatusStaged, waitKind: protocol.WaitKindStation, steps: true, core: true}}},
		{name: "a person has released it, held waiting for Core", ago: 2 * time.Hour, legs: []leg{parked, {status: protocol.StatusStaged, waitKind: protocol.WaitKindStation, steps: true, released: true}}},
		{name: "held at a lane gate", ago: 2 * time.Hour, legs: []leg{{status: protocol.StatusStaged}}},
		{name: "at a wait Core releases", ago: 2 * time.Hour, legs: []leg{{status: protocol.StatusStaged, waitKind: protocol.WaitKindVacate, steps: true}}},
		{name: "a changeover is open", ago: 2 * time.Hour, legs: []leg{parked}, setup: func(t *testing.T, l *idleLine) {
			_, err := l.db.DB.Exec(`INSERT INTO process_changeovers (process_id, to_style_id, state, started_at) VALUES (?, ?, 'running', ?)`,
				l.processID, l.styleID, time.Now().UTC().Format("2006-01-02 15:04:05"))
			testutil.MustNoErr(t, err, "open a changeover")
		}},
		{name: "a changeover ended half an hour ago", ago: 2 * time.Hour, legs: []leg{parked}, setup: func(t *testing.T, l *idleLine) {
			at := time.Now().Add(-30 * time.Minute).UTC().Format("2006-01-02 15:04:05")
			_, err := l.db.DB.Exec(`INSERT INTO process_changeovers (process_id, to_style_id, state, started_at, completed_at) VALUES (?, ?, 'completed', ?, ?)`,
				l.processID, l.styleID, at, at)
			testutil.MustNoErr(t, err, "end a changeover")
		}},
		{name: "someone restarted it half an hour ago", ago: 2 * time.Hour, legs: []leg{parked}, setup: func(t *testing.T, l *idleLine) {
			testutil.MustNoErr(t, processes.RestartKeepers(l.db.DB, l.nodeID, time.Now().Add(-30*time.Minute),
				domain.KeeperAutoReorder), "restart")
		}},
		{name: "the line was switched on half an hour ago", ago: 2 * time.Hour, legs: []leg{parked}, setup: func(t *testing.T, l *idleLine) {
			testutil.MustNoErr(t, processes.FlipAutoReorder(l.db.DB, l.processID, true, "Pat", domain.FlipFromProcesses,
				time.Now().Add(-30*time.Minute)), "switch the line on")
		}},
		{name: "the counter has failed since its last read", ago: 2 * time.Hour, legs: []leg{parked}, setup: func(t *testing.T, l *idleLine) {
			l.eng.stationHealth.onRead("PLC1", "COUNT", "not connected")
		}},
		{name: "the counter has not read since boot", ago: 2 * time.Hour, legs: []leg{parked}, setup: func(t *testing.T, l *idleLine) {
			l.eng.stationHealth = stationHealthTracker{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newIdleLine(t, tc.ago)
			ids := l.addLegs(t, tc.legs...)
			if tc.setup != nil {
				tc.setup(t, l)
			}
			l.eng.idleCancelLines()
			for _, id := range ids {
				if got := l.status(t, id); got == protocol.StatusCancelled {
					t.Errorf("order %d was cancelled", id)
				}
			}
			if got := l.hold(t); got != domain.HoldNone {
				t.Errorf("the position holds %q, want nothing", got)
			}
		})
	}
}

// TestIdleCancel_APartAfterTheStopEndsTheOff: the rule's idle hold ends at the
// first part the line counts after the stop. A person's hold and a retry do not end at a part.
func TestIdleCancel_APartAfterTheStopEndsTheOff(t *testing.T) {
	t.Parallel()
	t.Run("the rule's own hold", func(t *testing.T) {
		t.Parallel()
		l := newIdleLine(t, 61*time.Minute)
		l.addLegs(t, parked)
		l.eng.idleCancelLines()
		if got := l.hold(t); got != domain.HoldIdle {
			t.Fatalf("the position holds %q after the hour, want idle", got)
		}
		l.lastPart(t, -time.Second) // a part, a second after now: after the hold was set
		l.eng.idleCancelLines()
		if got := l.hold(t); got != domain.HoldNone {
			t.Errorf("the position holds %q after the line counted again, want nothing", got)
		}
	})
	for _, held := range []domain.KeeperHold{domain.HoldRetry, domain.HoldPerson} {
		t.Run("a "+string(held)+" hold through a stop and a restart", func(t *testing.T) {
			t.Parallel()
			l := newIdleLine(t, time.Minute)
			holdAt(t, l.eng, l.nodeID, domain.KeeperAutoReorder, held, time.Now().Add(-time.Minute), "Pat")
			l.eng.idleCancelLines()
			l.lastPart(t, 61*time.Minute)
			l.eng.idleCancelLines()
			l.lastPart(t, -2*time.Second)
			l.eng.idleCancelLines()
			if got := l.hold(t); got != held {
				t.Errorf("a part after a stop ended a %s hold (now %q); only a person's restart does", held, got)
			}
		})
	}
}

// TestLinesStopped_TheStoreIsRebuiltOnlyWithNoLineRunning: the station's rebuild of
// its file, which every tap and stroke waits for, is left while a line has counted a
// part inside its idle hour, or its counter does not read; it runs once none has. A
// station with no line has none running.
func TestLinesStopped_TheStoreIsRebuiltOnlyWithNoLineRunning(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		ago   time.Duration // the line's last part; zero for a station with no line
		deaf  bool          // its counter does not read
		built bool
	}{
		{name: "a part ten minutes ago", ago: 10 * time.Minute},
		{name: "a part an hour ago", ago: 61 * time.Minute, built: true},
		{name: "a part an hour ago, and the counter does not read", ago: 61 * time.Minute, deaf: true},
		{name: "no line", built: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			l := newIdleLine(t, c.ago)
			if c.deaf {
				l.eng.stationHealth.onRead("PLC1", "COUNT", "not connected")
			}
			if c.ago == 0 {
				_, err := l.db.Exec(`DELETE FROM line_counters`)
				testutil.MustNoErr(t, err, "no line")
			}
			if ran, err := l.db.VacuumIfFragmented(0, l.eng.LinesStopped); err != nil || ran != c.built {
				t.Errorf("rebuilt %v (%v), want %v", ran, err, c.built)
			}
		})
	}
}
