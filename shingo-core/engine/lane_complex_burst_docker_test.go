//go:build docker

package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// A two-off line's brings as every swap type sends its fetch: a complex order
// whose pickup names the line's inbound source (shingo-edge refillPickup), an
// Empty pickup for a produce position and a full of the part for a consume
// one. The two steps here are a Sequential position's Order B
// (BuildSequentialBackfillSteps).

// twoOffLine is a two-off line fed from one marked lane of two carts, front
// (depth 1) and deep, through the production scanner and the fleet simulator.
// The deep cart was loaded at held and the front one frontAge later.
type twoOffLine struct {
	db      *store.DB
	eng     *Engine
	sim     *simulator.SimulatorBackend
	group   string
	part    string
	empty   bool
	carts   []int64
	presses []string
}

func newTwoOffLine(t *testing.T, prefix string, empty bool, frontAge time.Duration) *twoOffLine {
	t.Helper()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	grp, _, slots := oneLaneGroup(t, db, prefix, 2)
	held := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)
	l := &twoOffLine{db: db, group: grp.Name, part: sd.Payload.Code, empty: empty}
	for i, s := range slots {
		label := fmt.Sprintf("%s-CART-%d", prefix, i+1)
		var id int64
		if empty {
			id = landAt(t, db, sd.BinType.ID, s.ID, label)
		} else {
			id = testdb.CreateBinAtNode(t, db, sd.Payload.Code, s.ID, label).ID
		}
		at := held
		if i == 0 {
			at = held.Add(frontAge)
		}
		_, err := db.Exec(`UPDATE bins SET created_at = $1::timestamptz,
			loaded_at = CASE WHEN loaded_at IS NULL THEN NULL ELSE $1::timestamptz END WHERE id = $2`, at, id)
		testutil.MustNoErr(t, err, "load time of "+label)
		l.carts = append(l.carts, id)
		press := &nodes.Node{Name: fmt.Sprintf("%s-PRESS-%d", prefix, i+1), Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(press), "create "+press.Name)
		l.presses = append(l.presses, press.Name)
	}
	l.sim = simulator.New()
	l.eng = newTestEngine(t, db, l.sim)
	return l
}

// bring asks for a cart for press i as its swap's fetch reaches Core.
func (l *twoOffLine) bring(uuid string, i int) {
	l.eng.Dispatcher().HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
		OrderUUID: uuid, Quantity: 1, ProcessNode: l.presses[i], PayloadCode: l.part,
		Steps: []protocol.ComplexOrderStep{
			{Action: protocol.ActionPickup, Node: l.group, Empty: l.empty},
			{Action: protocol.ActionDropoff, Node: l.presses[i]},
		},
	})
}

// inside is the brings whose pickup the fleet has, in the order given.
func (l *twoOffLine) inside(brings []*orders.Order) []string {
	var in []string
	for _, o := range brings {
		for _, b := range l.sim.BlocksForOrder(o.VendorOrderID) {
			if b.Action == protocol.ActionPickup {
				in = append(in, o.EdgeUUID)
				break
			}
		}
	}
	return in
}

// waitInside waits up to 10s for n brings to have their pickup with the fleet.
func (l *twoOffLine) waitInside(brings []*orders.Order, n int) []string {
	deadline := time.Now().Add(10 * time.Second)
	for len(l.inside(brings)) < n && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	return l.inside(brings)
}

// sendBoth sends the left and right brings and requires both sent, the left
// for the front cart and the right for the deep one.
func (l *twoOffLine) sendBoth(t *testing.T, uuids []string) []*orders.Order {
	t.Helper()
	for i, u := range uuids {
		l.bring(u, i)
	}
	sent, parked := burstState(t, l.db, uuids)
	if len(sent) != 2 || l.sim.OrderCount() != 2 {
		var why []string
		for _, o := range parked {
			why = append(why, fmt.Sprintf("%s: %s %s", o.EdgeUUID, o.Status, o.QueueCause))
		}
		t.Fatalf("%d brings sent (%d fleet orders), want both: the cart behind is in turn (parked: %s)",
			len(sent), l.sim.OrderCount(), strings.Join(why, ", "))
	}
	brings := make([]*orders.Order, len(uuids))
	for i, u := range uuids {
		brings[i] = testdb.RequireOrder(t, l.db, u)
		if c := testdb.OnlyCart(t, brings[i]); c == nil || *c != l.carts[i] {
			t.Fatalf("bring %s carries cart %v, want %d: brings take the carts in cart order", u, c, l.carts[i])
		}
	}
	return brings
}

// TestComplexBurst_TwoOffBringsFromOneLane_BothSentInCartOrder: a two-off
// line's left and right brings from one lane of two carts, empties for a
// produce line and fulls for a consume one. Both are sent at once, the left
// for the front cart and the right for the cart behind it, which is in turn as
// the front one is being collected. They enter one at a time in cart order:
// the right waits at the lane's waiting spot, and the left's lift lets it in.
//
// MUTATION (verified): tier 6 back to reachability, and stepNodeAt refusing a
// buried empty, refuses the produce line's right bring; heldNeedUnreachable
// reading any cart in front as burial parks the consume line's.
func TestComplexBurst_TwoOffBringsFromOneLane_BothSentInCartOrder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, prefix string
		empty        bool
	}{
		{"a produce line's empties", "CBE", true},
		{"a consume line's fulls", "CBF", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newTwoOffLine(t, tc.prefix, tc.empty, -time.Hour)
			uuids := []string{strings.ToLower(tc.prefix) + "-left", strings.ToLower(tc.prefix) + "-right"}
			brings := l.sendBoth(t, uuids)
			for k := range brings {
				if in := l.waitInside(brings, k+1); len(in) != k+1 || in[k] != uuids[k] {
					t.Fatalf("after %d lift(s) the brings with a pickup are %v, want %v: one at a time, "+
						"in cart order", k, in, uuids[:k+1])
				}
				if k < len(brings)-1 {
					liftFrontCart(t, l.sim, brings[k])
				}
			}
		})
	}
}

// TestComplexReaim_CancellingTheLeftBringReaimsTheRightAtTheFrontCart: the
// left bring is cancelled before it lifts the front cart. Nobody collects that
// cart now, so the right bring, waiting at the spot for the deep one, is
// re-aimed at it and let in, as a plain pull is: a produce line's empty
// whatever its age (an empty carries no FIFO), a consume line's full when the
// group's rule would take the front cart (FIFO: no newer; the newer case is
// TestReaim_WhenAFullPullTakesTheFrontCartInEachShapeOfGroup).
func TestComplexReaim_CancellingTheLeftBringReaimsTheRightAtTheFrontCart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, prefix string
		empty        bool
		frontAge     time.Duration
		wantFront    bool
	}{
		{"a produce line's newer front empty", "CRE", true, time.Hour, true},
		{"a consume line's older front full", "CRF", false, -time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newTwoOffLine(t, tc.prefix, tc.empty, tc.frontAge)
			uuids := []string{strings.ToLower(tc.prefix) + "-left", strings.ToLower(tc.prefix) + "-right"}
			brings := l.sendBoth(t, uuids)
			if in := l.waitInside(brings, 1); len(in) != 1 || in[0] != uuids[0] {
				t.Fatalf("the brings with a pickup are %v, want the left alone", in)
			}
			l.eng.Dispatcher().HandleOrderCancel(testEnvelope(), &protocol.OrderCancel{OrderUUID: uuids[0], Reason: "operator"})

			right := testdb.RequireOrder(t, l.db, uuids[1])
			deadline := time.Now().Add(10 * time.Second)
			for tc.wantFront && time.Now().Before(deadline) {
				if c := testdb.OnlyCart(t, right); c != nil && *c == l.carts[0] && len(l.inside(brings[1:])) == 1 {
					break
				}
				time.Sleep(25 * time.Millisecond)
				right = testdb.RequireOrder(t, l.db, uuids[1])
			}
			c := testdb.OnlyCart(t, right)
			if onFront := c != nil && *c == l.carts[0]; onFront != tc.wantFront {
				t.Fatalf("the right bring carries cart %s (front %d, deep %d), want the front cart %v (cause %q)",
					cartText(c), l.carts[0], l.carts[1], tc.wantFront, right.QueueCause)
			}
			if in := l.inside(brings[1:]); tc.wantFront && len(in) != 1 {
				t.Errorf("the re-aimed right bring has no pickup with the fleet: it was not let in (cause %q)",
					right.QueueCause)
			}
		})
	}
}

// cartText prints an optional cart id.
func cartText(c *int64) string {
	if c == nil {
		return "none"
	}
	return fmt.Sprint(*c)
}
