package testdb

import (
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/store"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// crashSliverAge is how old a `dispatched` order with no vendor order id has to
// be before it is a finding rather than a race. It is the bound soakstat's
// checkArmoredWithNoVendorOrder uses against a running plant: the two are one
// assertion, and bounds that differed would let a green suite certify a plant
// that reports the fault. The hand opens an ask and `dispatched` is the
// fleet's yes, written with the vendor id; orders_dispatched_names_its_job
// refuses a vendorless `dispatched` write and is NOT VALID, so the clause finds
// only a row written before the rule. Five minutes is many multiples of one
// RDS request, and short enough to catch the wedge inside a shift.
const crashSliverAge = 5 * time.Minute

// AssertArmorMatchesStatus asks whether what each order holds agrees with what
// its status claims: the armor half of the question AssertNoPointerWedge asks
// of the pointer from the acquiring side. Its clauses, each on its function:
//
//   - a `dispatched` order is armored (assertDispatchedIsArmored);
//   - a `dispatched` order with no vendor order id is young (assertNoOldCrashSliver);
//   - no ask is left open (assertNoAskLeftOpen);
//   - a waiting order holds nothing hard (assertNothingHeldAtRest);
//   - a window row stands where its order delivers (assertWindowRowIsItsDrop).
//
// Open's end-of-test sweep runs it behind the wedge sweep's probe and opt-out.
func AssertArmorMatchesStatus(t testing.TB, db *store.DB) {
	t.Helper()
	assertDispatchedIsArmored(t, db)
	assertNoOldCrashSliver(t, db)
	assertNoAskLeftOpen(t, db)
	assertNothingHeldAtRest(t, db)
	assertWindowRowIsItsDrop(t, db)
}

// assertDispatchedIsArmored reports a `dispatched` order holding the cart its
// row names by neither a hard claim nor a confirmed reservation: a robot is
// committed to that bin, and it is left to the next demand. Only an order with
// a cart row is asked (a compound parent carries no cargo; a fixture row at
// `dispatched` for a status guard claims no material). The compound family
// counts as the holder (the parent, a sibling leg, or a parent's own child):
// each leg claims in its hand and the last to claim holds
// (store.ClaimCompoundLegBinTx), so a leg whose bin a sibling holds is armored.
// PIN: TestArmorAssertion_ACompoundSiblingsClaimIsArmor
func assertDispatchedIsArmored(t testing.TB, db *store.DB) {
	t.Helper()
	rows, err := db.DB.Query(`
		SELECT DISTINCT o.id, ob.bin_id, COALESCE(o.order_type, '')
		  FROM orders o
		  JOIN order_bins ob ON ob.order_id = o.id
		 WHERE o.status = $1
		   -- Held by the order, or by anyone in its compound family: the parent,
		   -- a sibling leg, or (for a parent) one of its own children. See the
		   -- note above for why the family is the right grain.
		   AND NOT EXISTS (
		       SELECT 1 FROM bins b
		        WHERE b.id = ob.bin_id
		          AND (b.claimed_by = o.id
		               OR b.claimed_by = o.parent_order_id
		               OR b.claimed_by IN (
		                   SELECT s.id FROM orders s
		                    WHERE s.parent_order_id = COALESCE(o.parent_order_id, o.id)
		               ))
		   )
		   AND NOT EXISTS (
		       SELECT 1 FROM reservations r
		        WHERE r.order_id = o.id AND r.resource_kind = 'bin' AND r.bin_id = ob.bin_id
		          AND r.state = 'confirmed'
		   )
		 ORDER BY o.id`, string(protocol.StatusDispatched))
	if err != nil {
		t.Fatalf("AssertArmorMatchesStatus: scan dispatched orders: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var orderID, binID int64
		var orderType string
		if err := rows.Scan(&orderID, &binID, &orderType); err != nil {
			t.Fatalf("AssertArmorMatchesStatus: scan row: %v", err)
		}
		t.Errorf("UNARMORED DISPATCH: order %d (%s) is `dispatched` toward bin %d and holds neither "+
			"the claim nor a confirmed reservation on it.\n"+
			"    A robot is committed to that bin and the bin is available to the next demand. "+
			"Find the release that ran while the order was still moving.",
			orderID, orderType, binID)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("AssertArmorMatchesStatus: dispatched orders: %v", err)
	}
}

// assertNoOldCrashSliver reports a `dispatched` order with an empty
// vendor_order_id older than crashSliverAge. The fleet's yes is the vendor id,
// never the status: such an order holds its claims and its lane while nothing
// tracks it (the poller's re-registration, Engine.loadActiveOrders, selects
// non-empty vendor ids only), and nothing else asks about the empty case.
func assertNoOldCrashSliver(t testing.TB, db *store.DB) {
	t.Helper()
	rows, err := db.DB.Query(`
		SELECT id, COALESCE(order_type, ''), EXTRACT(EPOCH FROM ($2::timestamptz - updated_at))::bigint
		  FROM orders
		 WHERE status = $1
		   AND COALESCE(vendor_order_id, '') = ''
		   AND updated_at < $2::timestamptz - ($3::int * INTERVAL '1 second')
		 ORDER BY id`,
		string(protocol.StatusDispatched), clock.Now().UTC(), int(crashSliverAge.Seconds()))
	if err != nil {
		t.Fatalf("AssertArmorMatchesStatus: scan the crash sliver: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var orderID, ageSec int64
		var orderType string
		if err := rows.Scan(&orderID, &orderType, &ageSec); err != nil {
			t.Fatalf("AssertArmorMatchesStatus: scan sliver row: %v", err)
		}
		t.Errorf("CRASH SLIVER: order %d (%s) has been `dispatched` with an empty vendor_order_id "+
			"for %s.\n"+
			"    The fleet's yes is the vendor id, never the status. Core wrote the status and the "+
			"create never landed, so this order holds its claims and its lane while nothing polls "+
			"it — the poller's re-registration selects non-empty ids only.",
			orderID, orderType, protocol.FormatDuration(time.Duration(ageSec)*time.Second))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("AssertArmorMatchesStatus: crash sliver: %v", err)
	}
}

// assertNothingHeldAtRest reports a waiting order holding anything hard
// (orders.HoldsAtRestSQL: no top-level pre-dispatch order holds
// bins.claimed_by, nodes.claimed_by, or a confirmed slot, mouth other than a
// dig lock, or occupancy row). A hard hold is taken for the fleet call, so what
// a waiting order holds hard is withheld from every other order while it
// waits; its own soft reservations are what it keeps. It asks whether or not a
// reservation of the order's own stands behind a claim; a fixture whose point
// is a hard hold builds its order at `dispatched`.
// PIN: TestArmorAssertion_CatchesAHoldAtRest
func assertNothingHeldAtRest(t testing.TB, db *store.DB) {
	t.Helper()
	held, err := orders.ListHoldsAtRest(db.DB)
	if err != nil {
		t.Fatalf("AssertArmorMatchesStatus: list holds at rest: %v", err)
	}
	for _, h := range held {
		t.Errorf("HOLD AT REST: %s.\n"+
			"    A hard hold is taken for the fleet call; an order that has not reached "+
			"`dispatched` has none, so what it holds is withheld from every other order while it "+
			"waits. A fixture whose point is a hard hold builds its order at `dispatched`.", h.Line())
	}
}

// assertWindowRowIsItsDrop reports a live root order whose own slot row is not
// on the node it delivers to, by name or as a dot name's last element. A plain
// order holds its drop as a slot row, from its issue (Need.Window) or its
// acquire (holdPosition), and each re-aim should let go of that row before it
// moves the delivery (the count-driven re-aim in applyTransport, the dug-lane
// redirect, the back-to-group arm). Not asked of a group drop's paper
// (GroupRoomTag, a unit of the group's room on a slot the release chooses
// again), a dig's parking (a leg's), or a complex order, which holds its
// steps' drops.
func assertWindowRowIsItsDrop(t testing.TB, db *store.DB) {
	t.Helper()
	rows, err := db.DB.Query(`
		SELECT o.id, o.delivery_node, n.name
		  FROM reservations r JOIN orders o ON o.id = r.order_id JOIN nodes n ON n.id = r.node_id
		 WHERE r.resource_kind = 'slot' AND `+reservations.ActiveStateSQL("r.")+`
		   AND COALESCE(r.reserved_by, '') NOT IN ($1, $2)
		   AND o.parent_order_id IS NULL AND o.order_type <> $3
		   AND o.status NOT IN (`+protocol.TerminalStatusSQLList()+`)
		   AND COALESCE(o.delivery_node, '') <> ''
		   AND o.delivery_node <> n.name AND right(o.delivery_node, length(n.name) + 1) <> '.' || n.name
		 ORDER BY o.id`, reservations.GroupRoomTag, reservations.ByDigParking, string(protocol.OrderTypeComplex))
	if err != nil {
		t.Fatalf("AssertArmorMatchesStatus: scan slot rows off their drop: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var delivery, node string
		if err := rows.Scan(&id, &delivery, &node); err != nil {
			t.Fatalf("AssertArmorMatchesStatus: scan a slot row off its drop: %v", err)
		}
		t.Errorf("WINDOW OFF ITS DROP: order %d holds a slot row on %s and delivers to %s.\n"+
			"    A re-aim lets go of the order's row before it moves the delivery; a row left on the "+
			"old drop holds a window nothing is coming to.", id, node, delivery)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("AssertArmorMatchesStatus: read the slot rows off their drop: %v", err)
	}
}

// askLeftOpenOK records the tests that end with an ask open on purpose. Guarded
// by the wedge sweep's lock: the two opt-outs are read by one sweep.
var askLeftOpenOK = map[string]bool{}

// ExpectAskLeftOpen opts one test out of the end-of-test open-ask clause: a test
// that stops Core inside a create, whose ask is then the one record of the job
// it asked for, or one that writes an ask to ask a reader about it. A fixture
// ask (testdb.AskingFor, SeedAsk) calls it. It is keyed by the top-level test
// and not cleared: a subtest's fixture ask lands in a database its parent
// opened and its parent's sweep reads, a test can open two databases, each
// swept, and a cleanup to clear it would have to run after every sweep, which
// cleanups registered after Open do not (they run last-in first-out). Test
// names are unique in a run, so it is callable any time and stays set.
func ExpectAskLeftOpen(t testing.TB, why string) {
	t.Helper()
	if why == "" {
		t.Fatal("ExpectAskLeftOpen needs a reason")
	}
	wedgeSweepMu.Lock()
	askLeftOpenOK[rootTestName(t)] = true
	wedgeSweepMu.Unlock()
}

// rootTestName is the top-level test of t: its name up to the first slash.
func rootTestName(t testing.TB) string {
	name := t.Name()
	if before, _, ok := strings.Cut(name, "/"); ok {
		return before
	}
	return name
}

// assertNoAskLeftOpen is the open-ask clause: every ask is answered before the
// call that opened it returns. The fleet's yes names the job and closes it; a no
// closes it and demotes the hand in one transaction (refuseAsk); an ending
// during the create cancels the job, and the ask closes or moves to the ended
// row for the terminate chase. An ask still open when the test ends is a
// refusal arm that skipped refuseAsk, or a yes that was not written: the order
// is held as asked, with its holds, and no status move lands on it.
func assertNoAskLeftOpen(t testing.TB, db *store.DB) {
	t.Helper()
	wedgeSweepMu.Lock()
	ok := askLeftOpenOK[rootTestName(t)]
	wedgeSweepMu.Unlock()
	if ok {
		return
	}
	rows, err := db.DB.Query(`SELECT id, status, asked_vendor_order_id FROM orders
		WHERE asked_vendor_order_id <> '' ORDER BY id`)
	if err != nil {
		t.Fatalf("AssertArmorMatchesStatus: scan open asks: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var status, asked string
		if err := rows.Scan(&id, &status, &asked); err != nil {
			t.Fatalf("AssertArmorMatchesStatus: scan open ask: %v", err)
		}
		t.Errorf("ASK LEFT OPEN: order %d (%s) is still asking the fleet for %s at the end of the test.\n"+
			"    Every ask is answered before its call returns: the yes names the job, a no closes it and "+
			"demotes the hand, an ending cancels the job. Find the refusal arm that skipped refuseAsk.",
			id, status, asked)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("AssertArmorMatchesStatus: open asks: %v", err)
	}
}

// sweepProbeSQL reads some of the columns the end-of-test sweeps read (orders'
// status, vendor_order_id, updated_at and asked_vendor_order_id, and
// order_bins.bin_id): a test that renamed one on purpose fails it, and the
// sweeps then stay out of its way. It does not read every column they read, so
// a test that breaks another one (order_type, parent_order_id, delivery_node,
// a reservations or bins column) still meets the sweep. It must run on every
// database the migrations build, or no sweep runs after any test.
// PIN: TestSweepProbe_RunsOnAMigratedDatabase
const sweepProbeSQL = `SELECT o.id, o.status, o.vendor_order_id, o.updated_at, o.asked_vendor_order_id, ob.bin_id
	FROM orders o LEFT JOIN order_bins ob ON ob.order_id = o.id LIMIT 1`
