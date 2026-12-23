// An operator's REQUEST on the wire, from the Edge's press to a robot, when
// the wire is slow, down or out of order. Real: the Edge engine against
// SQLite, Core's engine against Postgres on the fleet simulator, and Core's
// ingestor, tables and scan (the keep-staged recovery cell on a line that
// keeps no spare). By hand: the wire between them.
//
//go:build docker

package scenarios

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/outbox"

	"shingoedge/domain"
	edgeengine "shingoedge/engine"
	edgemessaging "shingoedge/messaging"
	edgestore "shingoedge/store"
)

// requestShapes are the two floors a REQUEST finds: a bin on the line, which
// the swap takes away, or none, where Core leaves the taking away out. The
// station sends the same whole swap for both.
var requestShapes = []struct {
	name string
	bare bool
}{
	{"a swap", false},
	{"a swap at a bare line", true},
}

// newRequestCell is a two-robot consume line that keeps no spare, its bin on
// it, or bare; the market is stocked.
func newRequestCell(t *testing.T, bare bool) *ksrCell {
	t.Helper()
	c := newKsrCell(t, ksrOpts{role: protocol.ClaimRoleConsume, mode: protocol.SwapModeTwoRobot, plain: true, bareSpot: true})
	if bare {
		c.takeLineBinOff()
		c.settle()
	}
	return c
}

// requested presses REQUEST and returns the orders it made, their messages
// still in the Edge's outbox.
func (c *ksrCell) requested() []domain.Order {
	c.t.Helper()
	before := c.lastID()
	c.operatorRequest()
	made := c.newRows(before)
	if len(made) == 0 {
		c.t.Fatal("fixture: REQUEST made no order")
	}
	return made
}

// requestRuns holds that a REQUEST gets its bin: Core has every order of it,
// gives each a robot or, with nothing for it to take away, leaves it out, and
// the line ends with one new bin on it. It returns the orders given a robot,
// and how many of them waited for the operator's RELEASE.
func (c *ksrCell) requestRuns(made []domain.Order) (robots []domain.Order, waited int) {
	c.t.Helper()
	c.tick()
	lost := false
	for _, o := range made {
		if _, err := c.core.eng.DB().GetOrderByUUID(o.UUID); err != nil {
			lost = true
			c.t.Errorf("order %d (%s to %s) never reached Core's orders (%v): no robot comes, and the Edge's row reads %s",
				o.ID, o.OrderType, o.DeliveryNode, err, c.edgeRow(o.ID).Status)
		}
	}
	if lost {
		return nil, 0
	}
	c.driveUntil("every order of the REQUEST with the fleet or left out", func() bool {
		robots = robots[:0]
		for _, o := range made {
			switch co := c.coreOf(o); {
			case co.VendorOrderID != "":
				robots = append(robots, o)
			case co.Status != protocol.StatusSkipped:
				return false
			}
		}
		return len(robots) > 0
	})
	if len(robots) == len(made) {
		c.finishSwap("the REQUEST's swap", slices.Clone(robots), nil)
		c.lineHoldsOneNew("the REQUEST's swap", c.typeA)
		return robots, len(robots)
	}
	for _, o := range robots {
		if _, whole := c.fleetBlocks(o); whole {
			c.drive(c.coreOf(o), "RUNNING", "FINISHED")
			continue
		}
		waited++
		c.drive(c.coreOf(o), "RUNNING", "WAITING")
		c.eventually("the robot at its wait", func() bool { return c.edgeRow(o.ID).Status == protocol.StatusStaged })
		mustNil(c.t, c.edge.Engine.ReleaseStagedOrders(c.nodeID, edgeengine.ReleaseDisposition{CalledBy: "SYN-OPERATOR"}),
			"RELEASE")
		c.settle()
		c.drive(c.coreOf(o), "RUNNING", "FINISHED")
	}
	c.settle()
	c.lineHoldsOneNew("the REQUEST at a bare line", c.typeA)
	return robots, waited
}

// aheadClock is the wall clock read ahead of itself: a process's clock once
// that much time has passed.
type aheadClock struct {
	clock.Clock
	ahead time.Duration
}

func (a aheadClock) Now() time.Time { return a.Clock.Now().Add(a.ahead) }

// TestScenario_ARequestCoreReadsLateStillRuns: a REQUEST pressed while Core is
// away waits on the wire, and Core reads it once it is back, however long
// that took. It gets its robots. At a line with no bin on it, one read inside
// ten minutes goes straight in; one read later still waits for the operator's
// RELEASE, since somebody may have fed the line by hand meanwhile.
// cost: 4 leaves one after another, each its own Core, Edge and databases: the Edge stamps the REQUEST, Core
// reads its age, and the robots are sent on both.
//
// serial: it sets the process clock (clock.SetDefault), which both sides' messages are stamped and read by
func TestScenario_ARequestCoreReadsLateStillRuns(t *testing.T) {
	for _, away := range []time.Duration{9 * time.Minute, 11 * time.Minute} {
		for _, shape := range requestShapes {
			t.Run(shape.name+" read after "+away.String(), func(t *testing.T) {
				c := newRequestCell(t, shape.bare)
				made := c.requested()

				prev := clock.Default()
				clock.SetDefault(aheadClock{Clock: clock.Real(), ahead: away})
				t.Cleanup(func() { clock.SetDefault(prev) })
				robots, waited := c.requestRuns(made)
				if old := away > 10*time.Minute; shape.bare && (waited == 1) != old {
					for _, o := range robots {
						t.Logf("order %d: Core's plan %v", o.ID, c.coreStops(c.coreOf(o)))
					}
					t.Errorf("at a bare line, read after %v: %d robots waited for a RELEASE, want one only past ten minutes",
						away, waited)
				}
			})
		}
	}
}

// TestScenario_AnOlderEdgesLateRequestIsNotRun: an Edge before REQUEST kept no
// deadline stamps one of ten minutes on it, and Core still honours it: read in
// time it runs, read later Core drops it and holds no order.
// cost: 4 leaves one after another, each its own Core, Edge and databases: the deadline is on the message, and
// that no order is made shows only behind Core's real reader.
//
// serial: it sets the process clock (clock.SetDefault), which Core reads the deadline by
func TestScenario_AnOlderEdgesLateRequestIsNotRun(t *testing.T) {
	for _, away := range []time.Duration{9 * time.Minute, 11 * time.Minute} {
		for _, shape := range requestShapes {
			t.Run(shape.name+" read after "+away.String(), func(t *testing.T) {
				c := newRequestCell(t, shape.bare)
				made := c.requested()
				rows, err := c.edge.DB.ListPendingOutbox(edgemessaging.DrainBatchSize)
				mustNil(t, err, "the Edge's outbox")

				prev := clock.Default()
				clock.SetDefault(aheadClock{Clock: clock.Real(), ahead: away})
				t.Cleanup(func() { clock.SetDefault(prev) })
				for _, row := range rows {
					var env protocol.Envelope
					mustNil(t, json.Unmarshal(row.Payload, &env), "the message")
					if isRequest(env.Type) {
						env.ExpiresAt = env.Timestamp.Add(10 * time.Minute)
					}
					raw, err := json.Marshal(env)
					mustNil(t, err, "the older Edge's message")
					c.side.Ingestor.HandleRaw(raw)
					mustNil(t, c.edge.DB.AckOutbox(row.ID), "sent")
				}
				if away < 10*time.Minute {
					c.requestRuns(made)
					return
				}
				for _, o := range made {
					if co, err := c.core.eng.DB().GetOrderByUUID(o.UUID); !errors.Is(err, sql.ErrNoRows) {
						t.Errorf("order %d is at Core (%+v, %v), want its request dropped at its deadline", o.ID, co, err)
					}
				}
			})
		}
	}
}

// requestWire is the Edge's side of the orders topic as its outbox drainer
// has it: the outbox table, and a broker that hands Core's reader what it
// takes and refuses what refuse names, by the drainer's pass (its first is 1)
// and the message's type.
type requestWire struct {
	*edgestore.DB
	core   *protocol.Ingestor
	refuse func(pass int, msgType string) bool

	mu      sync.Mutex
	pass    int
	offered map[string]string // a message's id to its bytes at its first offer
	changed []string          // the ids offered again with other bytes
}

func (w *requestWire) passes() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pass
}

// ListPendingOutbox begins a pass. The adapter is what shingoedge/messaging's
// NewOutboxDrainer builds, which needs a Kafka client.
func (w *requestWire) ListPendingOutbox(limit int) ([]outbox.Message, error) {
	w.mu.Lock()
	w.pass++
	w.mu.Unlock()
	rows, err := w.DB.ListPendingOutbox(limit)
	if err != nil {
		return nil, err
	}
	out := make([]outbox.Message, len(rows))
	for i, m := range rows {
		out[i] = outbox.Message{ID: m.ID, Payload: m.Payload, MsgType: m.MsgType, Retries: m.Retries}
	}
	return out, nil
}

func (w *requestWire) PurgeOldOutbox(delivered, deadLetter time.Duration) (int, error) {
	n, err := w.DB.PurgeOldOutbox(delivered, deadLetter)
	return int(n), err
}

func (w *requestWire) Publish(_ string, payload []byte) error {
	hdr, err := protocol.ParseHeader(payload, nil)
	if err != nil {
		return err
	}
	w.mu.Lock()
	if first, again := w.offered[hdr.ID]; again && first != string(payload) {
		w.changed = append(w.changed, hdr.Type+" "+hdr.ID)
	}
	w.offered[hdr.ID] = string(payload)
	w.mu.Unlock()
	if w.refuse(w.passes(), hdr.Type) {
		return errors.New("broker unreachable")
	}
	w.core.HandleRaw(payload)
	return nil
}

// IsConnected is the Edge client's: a writer exists, reachable or not.
func (w *requestWire) IsConnected() bool { return true }

// drain runs the Edge's outbox drainer over the cell's outbox and Core's
// reader for passes whole passes, the broker refusing what refuse names. A
// message offered again is the one first offered, byte for byte: its ts stays
// the press's, by which Core tells a request that waited from a new one.
func (c *ksrCell) drain(passes int, refuse func(pass int, msgType string) bool) {
	c.t.Helper()
	w := &requestWire{DB: c.edge.DB, core: c.side.Ingestor, refuse: refuse, offered: map[string]string{}}
	d := outbox.NewDrainer(w, w, "shingo.orders", 2*time.Millisecond, edgemessaging.DrainBatchSize)
	d.Start()
	defer func() {
		d.Stop()
		if len(w.changed) != 0 {
			c.t.Errorf("offered again with other bytes than at first: %v", w.changed)
		}
	}()
	for deadline := time.Now().Add(30 * time.Second); w.passes() <= passes; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			c.t.Fatalf("the Edge's drainer made %d passes in 30 s, want %d", w.passes(), passes)
		}
	}
}

// outlasted is a number of refusing passes that uses up every try of a REQUEST's
// messages, two for a swap: the second is offered only as the drainer tries to
// step past the first, once in MaxRetries passes.
const outlasted = outbox.MaxRetries * (outbox.MaxRetries + 2)

// TestScenario_ARequestOutlastsABrokerOutage: the broker refuses every message
// for a number of the drainer's passes, then takes them. A REQUEST pressed as
// the outage began gets its robots once the broker is back, whether the outage
// was shorter than the outbox's tries or longer.
// cost: 4 leaves, each its own Core, Edge and databases: the tries are the Edge's outbox's and the robots are
// Core's, with the refusing broker between.
func TestScenario_ARequestOutlastsABrokerOutage(t *testing.T) {
	t.Parallel()
	for _, refused := range []int{outbox.MaxRetries - 1, outlasted} {
		for _, shape := range requestShapes {
			t.Run(fmt.Sprintf("%s refused %d times", shape.name, refused), func(t *testing.T) {
				t.Parallel()
				c := newRequestCell(t, shape.bare)
				made := c.requested()
				c.drain(refused+2, func(pass int, _ string) bool { return pass <= refused })
				c.requestRuns(made)
			})
		}
	}
}

func isRequest(msgType string) bool {
	return msgType == protocol.TypeOrderRequest || msgType == protocol.TypeComplexOrderRequest
}

// noRobotIsLeft holds that no order of a REQUEST that was ended, by its CANCEL
// or a changeover's START, is still worked once the two sides have settled:
// what Core and the fleet hold for it has ended.
func (c *ksrCell) noRobotIsLeft(made []domain.Order) {
	c.t.Helper()
	left, err := c.edge.DB.ListPendingOutbox(edgemessaging.DrainBatchSize)
	mustNil(c.t, err, "the Edge's outbox")
	if len(left) != 0 {
		c.t.Fatalf("fixture: %d messages are still on the Edge's outbox, want what ended the REQUEST sent", len(left))
	}
	for i := 0; i < 5; i++ {
		c.tick()
	}
	for _, o := range made {
		co, err := c.core.eng.DB().GetOrderByUUID(o.UUID)
		if errors.Is(err, sql.ErrNoRows) {
			continue // Core never made it
		}
		mustNil(c.t, err, "Core's order")
		if !protocol.IsTerminal(co.Status) {
			c.t.Errorf("order %d (%s to %s) was ended by the station, whose row reads %s, and Core is working it: %s, fleet job %q (%s)",
				o.ID, o.OrderType, o.DeliveryNode, c.edgeRow(o.ID).Status, co.Status, co.VendorOrderID, c.vendorState(co.VendorOrderID))
		}
	}
}

// TestScenario_ACancelBehindItsRequestEndsIt: REQUEST, then CANCEL, wherever
// the outbox has got to with the REQUEST. One the broker has not taken is taken
// back, and Core, sent the CANCEL alone, makes no order. One the broker takes as
// CANCEL is pressed reaches Core first and the CANCEL ends it. Either way no
// robot is left on the REQUEST's orders.
// cost: 8 leaves, each its own Core, Edge and databases: which message reaches Core first is settled between
// the Edge's outbox and Core's reader, and neither side alone has both.
func TestScenario_ACancelBehindItsRequestEndsIt(t *testing.T) {
	t.Parallel()
	for _, when := range []struct {
		name   string
		refuse func(pass int, press func()) bool // the broker's answer to a REQUEST; nil presses CANCEL before any pass
		passes int                               // passes before CANCEL is pressed, for a REQUEST refused in all of them
		core   bool                              // Core reads the REQUEST
	}{
		{name: "not sent yet"},
		{name: "every try refused", passes: outlasted},
		{name: "refused as CANCEL is pressed", refuse: func(_ int, press func()) bool { press(); return true }},
		{name: "taken as CANCEL is pressed", refuse: func(_ int, press func()) bool { press(); return false }, core: true},
	} {
		for _, shape := range requestShapes {
			t.Run(shape.name+" "+when.name, func(t *testing.T) {
				t.Parallel()
				c := newRequestCell(t, shape.bare)
				made := c.requested()
				press := sync.OnceFunc(func() {
					for _, o := range made {
						mustNil(t, c.edge.Engine.OrderManager().CancelOrderByPerson(o.ID, "SYN-OPERATOR"), "CANCEL")
					}
				})
				if when.passes > 0 {
					c.drain(when.passes, func(int, string) bool { return true })
				}
				if when.refuse == nil {
					press()
				}
				c.drain(4, func(pass int, msgType string) bool {
					return when.refuse != nil && isRequest(msgType) && when.refuse(pass, press)
				})
				c.noRobotIsLeft(made)
				for _, o := range made {
					_, err := c.core.eng.DB().GetOrderByUUID(o.UUID)
					if atCore := !errors.Is(err, sql.ErrNoRows); atCore != when.core {
						t.Errorf("Core holds order %d: %v (%v), want %v", o.ID, atCore, err, when.core)
					}
				}
			})
		}
	}
}

// aMinute is the Edge's minute pass, run to its end (the second tick is taken
// once the first pass is over), and its heartbeat with Core's ack.
func (c *ksrCell) aMinute() {
	c.t.Helper()
	c.sweep()
	c.sweep()
	mustNil(c.t, c.edge.Heartbeat(), "the heartbeat")
	c.settle()
}

// TestScenario_AStartBehindARefusedRequestStillClearsTheLine: REQUEST, then a
// changeover's confirmed START, both on the Edge's outbox, the broker refusing
// the REQUEST. Core reads the REQUEST first and START's act ends its orders.
// Read the other way round, the act finds no order of the old style to end and
// the REQUEST lands behind it, bringing the old part to a line the changeover
// waits to clear. Within two minutes the act is asked again and ends it.
// cost: 6 leaves, each its own Core, Edge and databases: the order the two messages are read in decides, and
// the act is asked, answered and asked again across the wire.
func TestScenario_AStartBehindARefusedRequestStillClearsTheLine(t *testing.T) {
	t.Parallel()
	for _, refused := range []int{0, 1, outlasted} {
		for _, shape := range requestShapes {
			t.Run(fmt.Sprintf("%s refused %d times", shape.name, refused), func(t *testing.T) {
				t.Parallel()
				c := newRequestCell(t, shape.bare)
				made := c.requested()
				co, err := c.edge.Engine.StartChangeover(c.processID, c.styleB, "SYN-OPERATOR", "", true)
				mustNil(t, err, "START, confirmed")
				c.drain(refused+4, func(pass int, msgType string) bool { return pass <= refused && isRequest(msgType) })
				c.aMinute()
				c.aMinute()
				c.noRobotIsLeft(made)
				task, err := c.edge.DB.GetChangeoverNodeTaskByNode(co.ID, c.nodeID)
				mustNil(t, err, "the line's task")
				if task.State == domain.NodeTaskWaiting || task.NextMaterialOrderID == nil {
					t.Errorf("the line reads %s with order %v, want the changeover's own order made", task.State,
						task.NextMaterialOrderID)
				}
			})
		}
	}
}

// TestScenario_AStartPressedWithCoreAwayCompletes: START, confirmed, with a
// REQUEST's robots at work on the line and Core away for longer than the act
// lives. Core comes back, reads the act too late and does nothing; the act is
// asked again with nobody pressing anything, the old robots are let go, and
// the changeover's own swap is ordered and runs to its end.
//
// serial: it sets the process clock (clock.SetDefault), which Core reads the act's deadline by
func TestScenario_AStartPressedWithCoreAwayCompletes(t *testing.T) {
	c := newRequestCell(t, false)
	made := c.requested()
	c.eventually("the REQUEST's robots at work", func() bool {
		return !slices.ContainsFunc(made, func(o domain.Order) bool { return c.coreOf(o).VendorOrderID == "" })
	})
	before := c.lastID()
	_, err := c.edge.Engine.StartChangeover(c.processID, c.styleB, "SYN-OPERATOR", "", true)
	mustNil(t, err, "START, confirmed")

	prev := clock.Default()
	clock.SetDefault(aheadClock{Clock: clock.Real(), ahead: 5 * time.Minute})
	t.Cleanup(func() { clock.SetDefault(prev) })
	for range 3 {
		c.sweep() // the Edge's minutes with Core away
	}
	if rows := c.newRows(before); len(rows) != 0 {
		t.Fatalf("fixture: %d orders made with the old ones still at work, want none", len(rows))
	}
	c.runChangeover("Core back, nobody pressing START again", before, ksrLine)
	c.noRobotIsLeft(made)
}

// TestScenario_ARequestCoreNeverKeptIsEnded: the broker took a REQUEST's
// messages and Core holds neither order (its reader dropped them, or its
// database was restored from before them). No robot is coming and no word of
// Core's ever will, so the Edge asks about them and ends both. The line then
// offers REQUEST again, and that one gets its robots.
//
// serial: it sets the process clock (clock.SetDefault), which the asks are paced by
func TestScenario_ARequestCoreNeverKeptIsEnded(t *testing.T) {
	c := newRequestCell(t, false)
	made := c.requested()
	rows, err := c.edge.DB.ListUnsentOutboxByType([]string{protocol.TypeOrderRequest, protocol.TypeComplexOrderRequest})
	mustNil(t, err, "the REQUEST's messages")
	if len(rows) != len(made) {
		t.Fatalf("fixture: %d messages for the REQUEST's %d orders", len(rows), len(made))
	}
	for _, row := range rows {
		mustNil(t, c.edge.DB.AckOutbox(row.ID), "taken by the broker")
	}

	prev := clock.Default()
	t.Cleanup(func() { clock.SetDefault(prev) })
	minutes := 0
	pass := func() (ended int) {
		minutes++
		clock.SetDefault(aheadClock{Clock: clock.Real(), ahead: time.Duration(minutes) * time.Minute})
		c.aMinute()
		for _, o := range made {
			if protocol.IsTerminal(c.edgeRow(o.ID).Status) {
				ended++
			}
		}
		return ended
	}
	if n := pass(); n != 0 {
		t.Errorf("%d order(s) ended on the first answer, want none: one answer may have crossed the order on the wire", n)
	}
	for minutes < 12 && pass() < len(made) {
	}
	for _, o := range made {
		if s := c.edgeRow(o.ID).Status; s != protocol.StatusCancelled {
			t.Errorf("after %d minutes order %d, which Core does not hold, reads %s, want it ended", minutes, o.ID, s)
		}
	}
	if t.Failed() {
		return
	}
	c.requestRuns(c.requested())
}

// TestScenario_AReleaseCoreNeverTookIsSentAgain: the operator releases both
// robots of a swap and Core gets neither RELEASE. The board reads them
// released, so nobody can press again, and the robots stand. Asked about its
// orders, Core still holds both at their waits, and the station sends the
// releases again: the robots go and the line gets its bin, nobody pressing.
//
// serial: it sets the process clock (clock.SetDefault), which the asks are paced by
func TestScenario_AReleaseCoreNeverTookIsSentAgain(t *testing.T) {
	c := newRequestCell(t, false)
	_, _, supply, evac := c.swapStaged()
	legs := []domain.Order{evac, supply}
	mustNil(t, c.edge.Engine.ReleaseStagedOrders(c.nodeID, edgeengine.ReleaseDisposition{CalledBy: "SYN-OPERATOR"}), "RELEASE")
	released := func() bool {
		return !slices.ContainsFunc(legs, func(o domain.Order) bool { _, whole := c.fleetBlocks(o); return !whole })
	}
	for _, o := range legs {
		c.loseRelease(o)
	}
	c.settle()
	for _, o := range legs {
		if row := c.edgeRow(o.ID); !row.ReleaseSent || released() {
			t.Fatalf("fixture: order %d reads release_sent %v with the fleet holding %t, want sent and not released", o.ID,
				row.ReleaseSent, released())
		}
	}

	prev := clock.Default()
	t.Cleanup(func() { clock.SetDefault(prev) })
	minutes := 0
	for ; minutes < 12 && !released(); minutes++ {
		clock.SetDefault(aheadClock{Clock: clock.Real(), ahead: time.Duration(minutes+1) * time.Minute})
		c.aMinute()
	}
	if !released() {
		t.Fatalf("after %d minutes Core still holds the robots at their waits: evac %s, supply %s", minutes,
			c.coreOf(evac).Status, c.coreOf(supply).Status)
	}
	for _, o := range legs {
		c.drive(c.coreOf(o), "RUNNING", "FINISHED")
	}
	c.settle()
	c.lineHoldsOneNew("the swap", c.typeA)
}
