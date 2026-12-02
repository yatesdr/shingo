//go:build docker

package service

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// burial_shadow_docker_test.go: the instrument counts, and it refuses nothing.
// The soft count is the dataset (placements that buried a plan, which the
// guard allows and the held-bin path turns into digs) and the bypass count a
// tripwire (a hard claim buried without the guarded selector, expected zero).
// Both are asserted here, with the property they rest on: a placement over a
// fully encumbered lane behaves exactly as one over an empty lane.

// burialLane builds a LANE with `depth` depth-ordered slots and returns them
// shallow → deep. A lane rather than a bare parent because LaneForNode keys on
// the parent's node-type code, which is the instrument's cheap exit.
func burialLane(t *testing.T, db *store.DB, name string, depth int) []*nodes.Node {
	t.Helper()
	laneType, err := db.GetNodeTypeByCode(protocol.NodeClassLANE)
	testutil.MustNoErr(t, err, "get LANE node type")
	lane := &nodes.Node{Name: name + "-LANE", IsSynthetic: true, Enabled: true, NodeTypeID: &laneType.ID, ParentID: testdb.MarkedGroup(t, db, name+"-LANE-GRP")}
	testutil.MustNoErr(t, db.CreateNode(lane), "create lane")

	out := make([]*nodes.Node, 0, depth)
	for i := 0; i < depth; i++ {
		d := i
		s := &nodes.Node{Name: name + "-S" + string(rune('0'+i)), Enabled: true, ParentID: &lane.ID, Depth: &d}
		testutil.MustNoErr(t, db.CreateNode(s), "create slot")
		out = append(out, s)
	}
	return out
}

// binAt drops a bin into a slot.
func binAt(t *testing.T, db *store.DB, label string, slot *nodes.Node) *bins.Bin {
	t.Helper()
	bt := ensureDefaultBinType(t, db)
	b := &bins.Bin{BinTypeID: bt.ID, Label: label, NodeID: &slot.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(b), "create bin")
	return b
}

// softHold puts a PENDING bin reservation on b for a fresh live order and
// backdates it: an order parked before dispatch, holding the bin it will come
// back for, with no hard claim, because ConfirmForDispatch runs after the
// admission that parked it.
func softHold(t *testing.T, db *store.DB, b *bins.Bin, age time.Duration) *orders.Order {
	t.Helper()
	holder := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status, o.QueueCode = protocol.StatusQueued, string(protocol.QueueStorageRearranging)
	})
	testutil.MustNoErr(t, reservations.Acquire(db.DB, holder.ID, holder.ID, b.ID, "test"), "acquire soft hold")
	_, err := db.Exec(`UPDATE reservations SET created_at = NOW() - $1::interval WHERE order_id=$2 AND bin_id=$3`,
		age.String(), holder.ID, b.ID)
	testutil.MustNoErr(t, err, "backdate hold")
	return holder
}

// TestBurialShadow_CountsAPendingHoldBurial is the core case: a placement in
// front of a `pending-hold`, the bin the guard's claimed_by clause cannot see,
// which is why the instrument exists beside the guard.
func TestBurialShadow_CountsAPendingHoldBurial(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := newBinSvc(db)
	slots := burialLane(t, db, "BSPEND", 3)

	held := binAt(t, db, "BSPEND-HELD", slots[2]) // depth 2, deepest
	softHold(t, db, held, 3*time.Hour)

	// The placement: a bin arrives at depth 1, in front of the held one.
	arriving := binAt(t, db, "BSPEND-ARRIVE", slots[0])
	_, err := svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, 0)
	testutil.MustNoErr(t, err, "ApplyArrival")

	got := svc.BurialShadowTally()
	if got.Soft != 1 {
		t.Fatalf("tally = %+v, want exactly 1 soft burial. A placement at depth 1 walls a bin an "+
			"order is holding a plan on, which the guard deliberately allows", got)
	}
	if got.Bypass != 0 || got.DigUncovered != 0 {
		t.Errorf("tally = %+v, want the hard-claim counters empty — a soft hold is not a tripwire "+
			"event, and confusing the two makes the should-be-zero useless", got)
	}
	// The age is the cost side: it lower-bounds how long protecting this class
	// would have kept the lane closed, so a wrong age makes the trade unreadable.
	if got.SoftLongestHeld < 2*time.Hour+50*time.Minute || got.SoftLongestHeld > 3*time.Hour+10*time.Minute {
		t.Errorf("held-at-burial = %s, want about 3h (the hold's backdated age)", got.SoftLongestHeld)
	}
}

// TestBurialShadow_UnencumberedLaneCountsNothing is the narrowness assertion: an
// ordinary placement behind nothing, or in front of a bin nobody is waiting for,
// is not a burial. Without this the instrument could count every arrival and
// still look like it worked.
func TestBurialShadow_UnencumberedLaneCountsNothing(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := newBinSvc(db)
	slots := burialLane(t, db, "BSCLEAR", 3)

	// A bin at depth 2 that NOBODY holds, and a terminal order's stale interest
	// in another one — neither is a live hold.
	_ = binAt(t, db, "BSCLEAR-FREE", slots[2])

	arriving := binAt(t, db, "BSCLEAR-ARRIVE", slots[0])
	_, err := svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, 0)
	testutil.MustNoErr(t, err, "ApplyArrival")

	if got := svc.BurialShadowTally(); got.Soft != 0 || got.Bypass != 0 {
		t.Fatalf("tally = %+v, want 0 — nothing behind this placement is spoken for", got)
	}

	// And the other direction: a placement DEEPER than an occupied slot buries
	// nothing, because burial is about what is behind you, not in front.
	deeper := binAt(t, db, "BSCLEAR-DEEPER", slots[0])
	_, err = svc.ApplyArrival(deeper.ID, slots[2].ID, false, nil, 0)
	if err == nil {
		if got := svc.BurialShadowTally(); got.Soft != 0 || got.Bypass != 0 {
			t.Fatalf("tally = %+v after a deep placement, want 0", got)
		}
	}
}

// TestBurialShadow_HardClaimBuriedIsATripwire is the counter that must stay at
// zero. The burial guard refuses a placement in front of a hard-claimed bin at
// the store-slot selector, so the test drives the state directly (ApplyArrival
// takes a destination and does not consult the selector), as production
// cannot. Both hard flavours, a dispatched pickup and a dig leg's claim, land
// in the same counter, since the guard reads bins.claimed_by either way; the
// log line still names which kind of holder was walled.
func TestBurialShadow_HardClaimBuriedIsATripwire(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	slots := burialLane(t, db, "BSTRIP", 4)

	// Depth 3: a dig leg's claim, held from plan creation.
	legBin := binAt(t, db, "BSTRIP-LEG", slots[3])
	parent := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "reshuffling" })
	leg := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = "pending"
		o.ParentOrderID = &parent.ID
	})
	testdb.ClaimBinForTest(t, db, legBin.ID, leg.ID)

	// Depth 2: an ordinary dispatched pickup — a robot en route.
	hardBin := binAt(t, db, "BSTRIP-HARD", slots[2])
	dispatched := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
	testdb.ClaimBinForTest(t, db, hardBin.ID, dispatched.ID)

	// One placement at depth 1, by a PLAIN order, buries both.
	svc := newBinSvc(db)
	arriving := binAt(t, db, "BSTRIP-ARRIVE", slots[0])
	placer := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
	testdb.ClaimBinForTest(t, db, arriving.ID, placer.ID)
	_, err := svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, placer.ID)
	testutil.MustNoErr(t, err, "ApplyArrival")

	got := svc.BurialShadowTally()
	if got.Bypass != 2 {
		t.Fatalf("tally = %+v, want Bypass=2 — a placement that walls two bins robots are coming "+
			"for, from a path that did not consult the guarded selector", got)
	}
	if got.Soft != 0 || got.DigUncovered != 0 {
		t.Errorf("tally = %+v, want the other counters empty — the tripwire is only worth having "+
			"if nothing else can raise it", got)
	}
}

// commitOrderToFleetAt writes the order_history row the burial classifier reads:
// the moment this order's destination was committed and the robot started moving
// toward it. Written directly because the point of the test is the COMPARISON,
// not the lifecycle that produces the row.
func commitOrderToFleetAt(t *testing.T, db *store.DB, orderID int64, at time.Time) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO order_history (order_id, status, detail, created_at)
		VALUES ($1, 'in_transit', 'test: committed to fleet', $2)`, orderID, at.UTC())
	testutil.MustNoErr(t, err, "insert order_history")
}

// claimHeldSince backdates a bin's hold by moving the holder order and nothing
// else, the one source SpokenForBinsBehind reads, so the classifier sees a
// claim that existed before, or arrived after, the placing order's commit.
// Moving the reservation row too would put both stamps in one clock and hide
// the defect its test pins.
// PIN: TestBurialShadow_ReservationStampCannotDecideTheVerdict
func claimHeldSince(t *testing.T, db *store.DB, binID, holderID int64, at time.Time) {
	t.Helper()
	_, err := db.Exec(`UPDATE orders SET created_at=$2 WHERE id=$1`, holderID, at.UTC())
	testutil.MustNoErr(t, err, "backdate holder order")
	// And the holder's commit-to-fleet row, the moment a hard claim's hold began
	// (hardHoldBeganAt). testdb.CreateOrder writes a history row stamped at
	// real-now for the status it is given, which would date every backdated hold
	// to the moment the test ran.
	_, err = db.Exec(`UPDATE order_history SET created_at=$2
		WHERE order_id=$1 AND status IN ('dispatched','in_transit')`, holderID, at.UTC())
	testutil.MustNoErr(t, err, "backdate holder commit-to-fleet")
}

// TestBurialShadow_ReservationStampCannotDecideTheVerdict pins that a hold is
// dated in the order clock alone: the two clocks here are fifteen months apart,
// the real gap, and with COALESCE(reservations.created_at, orders.created_at)
// back in SpokenForBinsBehind this case reports Bypass=1.
//
// Scar: reservations.created_at took the database default, wall time, while
// orders.created_at is written from clock.Now(); on a sim a year ahead every
// reserved bin's hold predated the placer's resolve, and two demo runs printed
// ten and seven false GUARD BYPASSes, each naming a placement path that did
// not exist.
func TestBurialShadow_ReservationStampCannotDecideTheVerdict(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	slots := burialLane(t, db, "BSCLOCK", 4)
	svc := newBinSvc(db)

	buried := binAt(t, db, "BSCLOCK-HARD", slots[2])
	holder := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
	testdb.ClaimBinForTest(t, db, buried.ID, holder.ID)

	arriving := binAt(t, db, "BSCLOCK-ARRIVE", slots[0])
	placer := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
	testdb.ClaimBinForTest(t, db, arriving.ID, placer.ID)

	// The order clock. The holder was created a minute AFTER the selector chose
	// the placer's destination, so this is churn and nothing else.
	resolveDestinationAt(t, db, placer.ID, time.Now())
	claimHeldSince(t, db, buried.ID, holder.ID, time.Now().Add(time.Minute))

	// The wall clock, fifteen months behind, on the same bin's reservation row —
	// which is what a real sim database looks like. It must not be consulted.
	_, err := db.Exec(`UPDATE reservations SET created_at=$2 WHERE bin_id=$1`,
		buried.ID, time.Now().AddDate(-1, -3, 0).UTC())
	testutil.MustNoErr(t, err, "age the reservation into the wall clock")

	_, err = svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, placer.ID)
	testutil.MustNoErr(t, err, "ApplyArrival")

	got := svc.BurialShadowTally()
	if got.Churn != 1 || got.Bypass != 0 {
		t.Fatalf("tally = %+v, want Churn=1 Bypass=0 — the holder was created after the selector "+
			"looked, so this is churn. A reservation row stamped by a different clock must not be "+
			"able to turn it into the should-be-zero bucket", got)
	}
}

// TestBurialShadow_ApprovedThenInvalidatedIsNotABypass pins the split between
// a bypass and churn, decided by time rather than a threshold: a claim that
// landed after the gate approved the destination, during the drive to the
// slot, could not have been seen by any check, so it is churn, not a bypass.
// The two arms are the same fixture with the clock moved, so a classifier that
// keys on anything but the ordering fails one of them.
func TestBurialShadow_ApprovedThenInvalidatedIsNotABypass(t *testing.T) {
	t.Parallel()

	t.Run("claim arrived AFTER the placer was committed — churn", func(t *testing.T) {
		db := testdb.Open(t)
		slots := burialLane(t, db, "BSCHURN", 4)
		svc := newBinSvc(db)

		buried := binAt(t, db, "BSCHURN-HARD", slots[2])
		holder := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
		testdb.ClaimBinForTest(t, db, buried.ID, holder.ID)

		arriving := binAt(t, db, "BSCHURN-ARRIVE", slots[0])
		placer := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
		testdb.ClaimBinForTest(t, db, arriving.ID, placer.ID)

		// The placer was committed an hour ago; the buried claim landed just now,
		// i.e. while the robot was already driving.
		commitOrderToFleetAt(t, db, placer.ID, time.Now().Add(-time.Hour))
		claimHeldSince(t, db, buried.ID, holder.ID, time.Now())

		_, err := svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, placer.ID)
		testutil.MustNoErr(t, err, "ApplyArrival")

		got := svc.BurialShadowTally()
		if got.Churn != 1 || got.Bypass != 0 {
			t.Fatalf("tally = %+v, want Churn=1 Bypass=0 — the claim did not exist when the placer "+
				"was committed, so there is no placement path to find and the should-be-zero must "+
				"stay zero (PLAN R.3/R.4)", got)
		}
	})

	t.Run("claim already existed when the placer was committed — bypass", func(t *testing.T) {
		db := testdb.Open(t)
		slots := burialLane(t, db, "BSASKED", 4)
		svc := newBinSvc(db)

		buried := binAt(t, db, "BSASKED-HARD", slots[2])
		holder := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
		testdb.ClaimBinForTest(t, db, buried.ID, holder.ID)

		arriving := binAt(t, db, "BSASKED-ARRIVE", slots[0])
		placer := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
		testdb.ClaimBinForTest(t, db, arriving.ID, placer.ID)

		// The mirror image: the claim was already an hour old when the placer was
		// committed, so the selector would have seen it.
		claimHeldSince(t, db, buried.ID, holder.ID, time.Now().Add(-time.Hour))
		commitOrderToFleetAt(t, db, placer.ID, time.Now())

		_, err := svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, placer.ID)
		testutil.MustNoErr(t, err, "ApplyArrival")

		got := svc.BurialShadowTally()
		if got.Bypass != 1 || got.Churn != 0 {
			t.Fatalf("tally = %+v, want Bypass=1 Churn=0 — the claim predates the commit, so the "+
				"selector would have refused and reaching a burial means it was never asked", got)
		}
	})

	t.Run("no history row at all — counted LOUD", func(t *testing.T) {
		db := testdb.Open(t)
		slots := burialLane(t, db, "BSNOHIST", 4)
		svc := newBinSvc(db)

		buried := binAt(t, db, "BSNOHIST-HARD", slots[2])
		holder := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
		testdb.ClaimBinForTest(t, db, buried.ID, holder.ID)

		arriving := binAt(t, db, "BSNOHIST-ARRIVE", slots[0])
		placer := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
		testdb.ClaimBinForTest(t, db, arriving.ID, placer.ID)

		_, err := svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, placer.ID)
		testutil.MustNoErr(t, err, "ApplyArrival")

		// A tripwire that under-reports is worse than one that over-reports, so a
		// comparison that cannot be made takes the should-be-zero arm. Without this
		// the split would be a way to make the number look good by losing rows.
		got := svc.BurialShadowTally()
		if got.Bypass != 1 || got.Churn != 0 {
			t.Fatalf("tally = %+v, want Bypass=1 Churn=0 — an unanswerable comparison must fall to "+
				"the LOUD bucket, never the accepted one", got)
		}
	})
}

// resolveDestinationAt records when intake's store-slot selector chose this
// order's destination — the moment admission stamps for real.
func resolveDestinationAt(t *testing.T, db *store.DB, orderID int64, at time.Time) {
	t.Helper()
	_, err := db.Exec(`UPDATE orders SET destination_resolved_at=$2 WHERE id=$1`, orderID, at.UTC())
	testutil.MustNoErr(t, err, "stamp destination_resolved_at")
}

// TestBurialShadow_TheRaceBetweenResolveAndCommitIsNotABypass pins that the
// classifier asks the placer's resolve, not its fleet commit: intake resolves
// before the order row exists, and a full group's order commits minutes later.
// The three subtests above stamp no resolve and hold the commit-time fallback.
//
// Scar: on the lane-stress rig an order resolved onto a slot 41 ms before its
// commit was accused of ignoring a claim by an order that did not exist until
// 90 ms after that commit, and the investigation took it at face value.
// MUTATION: make selectorLookedAt consult OrderCommittedToFleetAt only; the
// raced arm reports Bypass=1 and fails.
func TestBurialShadow_TheRaceBetweenResolveAndCommitIsNotABypass(t *testing.T) {
	t.Parallel()

	// One anchor for both arms so the only thing that moves is where the claim
	// falls relative to the resolve. Absolute offsets, not time.Now() per line,
	// because the whole assertion is an ordering.
	resolvedAt := time.Now().Add(-2 * time.Hour)
	committedAt := resolvedAt.Add(30 * time.Minute)

	t.Run("claim landed after the resolve but BEFORE the commit — churn", func(t *testing.T) {
		db := testdb.Open(t)
		slots := burialLane(t, db, "BSRACE", 4)
		svc := newBinSvc(db)

		buried := binAt(t, db, "BSRACE-HARD", slots[2])
		holder := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
		testdb.ClaimBinForTest(t, db, buried.ID, holder.ID)

		arriving := binAt(t, db, "BSRACE-ARRIVE", slots[0])
		placer := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
		testdb.ClaimBinForTest(t, db, arriving.ID, placer.ID)

		// THE WINDOW. The selector looked, approved, and only then did the holder
		// come into existence and claim — with the commit still ahead of both.
		resolveDestinationAt(t, db, placer.ID, resolvedAt)
		claimHeldSince(t, db, buried.ID, holder.ID, resolvedAt.Add(10*time.Minute))
		commitOrderToFleetAt(t, db, placer.ID, committedAt)

		_, err := svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, placer.ID)
		testutil.MustNoErr(t, err, "ApplyArrival")

		got := svc.BurialShadowTally()
		if got.Churn != 1 || got.Bypass != 0 {
			t.Fatalf("tally = %+v, want Churn=1 Bypass=0 — the claim did not exist when the selector "+
				"looked, so no guard could have seen it. Keying on the COMMIT instead calls this a "+
				"bypass and sends an engineer hunting a placement path that does not exist", got)
		}
	})

	t.Run("claim already existed when the selector looked — still a bypass", func(t *testing.T) {
		db := testdb.Open(t)
		slots := burialLane(t, db, "BSRACEPRE", 4)
		svc := newBinSvc(db)

		buried := binAt(t, db, "BSRACEPRE-HARD", slots[2])
		holder := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
		testdb.ClaimBinForTest(t, db, buried.ID, holder.ID)

		arriving := binAt(t, db, "BSRACEPRE-ARRIVE", slots[0])
		placer := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
		testdb.ClaimBinForTest(t, db, arriving.ID, placer.ID)

		// THE OTHER SIDE OF THE SAME LINE, and the reason this arm is here: a fix
		// that made everything churn would pass the arm above and be worthless.
		// The claim predates the resolve, so the selector had it in view.
		resolveDestinationAt(t, db, placer.ID, resolvedAt)
		claimHeldSince(t, db, buried.ID, holder.ID, resolvedAt.Add(-10*time.Minute))
		commitOrderToFleetAt(t, db, placer.ID, committedAt)

		_, err := svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, placer.ID)
		testutil.MustNoErr(t, err, "ApplyArrival")

		got := svc.BurialShadowTally()
		if got.Bypass != 1 || got.Churn != 0 {
			t.Fatalf("tally = %+v, want Bypass=1 Churn=0 — the claim was already held when the "+
				"selector was consulted, so it would have refused. A real bypass must survive the "+
				"fix that silenced the false one", got)
		}
	})

	t.Run("the stamp wins over the commit, not the other way round", func(t *testing.T) {
		db := testdb.Open(t)
		slots := burialLane(t, db, "BSRACEPREC", 4)
		svc := newBinSvc(db)

		buried := binAt(t, db, "BSRACEPREC-HARD", slots[2])
		holder := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
		testdb.ClaimBinForTest(t, db, buried.ID, holder.ID)

		arriving := binAt(t, db, "BSRACEPREC-ARRIVE", slots[0])
		placer := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
		testdb.ClaimBinForTest(t, db, arriving.ID, placer.ID)

		// PRECEDENCE, ASSERTED DIRECTLY. Both facts are present and they disagree:
		// against the commit this is a bypass, against the resolve it is churn.
		// Which one the classifier reaches for is the entire change, and without
		// this arm the two above could both pass on an implementation that merely
		// took whichever timestamp was earlier.
		resolveDestinationAt(t, db, placer.ID, resolvedAt)
		claimHeldSince(t, db, buried.ID, holder.ID, resolvedAt.Add(1*time.Minute))
		commitOrderToFleetAt(t, db, placer.ID, committedAt)

		_, err := svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, placer.ID)
		testutil.MustNoErr(t, err, "ApplyArrival")

		got := svc.BurialShadowTally()
		if got.Churn != 1 {
			t.Fatalf("tally = %+v, want Churn=1 — with both timestamps present and disagreeing, the "+
				"recorded resolve is the one that answers 'could the selector have seen it'", got)
		}
	})
}

// TestBurialShadow_DigPlacementIsCountedApart keeps the tripwire clean.
//
// A reshuffle picks its shuffle slots through findShuffleSlots, which has its own
// candidate predicate and never calls the store-slot selector — deliberately, so
// that a guard can never refuse the moves that exist to unbury things. A dig leg
// burying a claimed bin is therefore a KNOWN gap, not a bypass, and counting it
// as one would make the should-be-zero permanently dirty and useless.
func TestBurialShadow_DigPlacementIsCountedApart(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	slots := burialLane(t, db, "BSDIG", 4)

	hardBin := binAt(t, db, "BSDIG-HARD", slots[2])
	owner := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
	testdb.ClaimBinForTest(t, db, hardBin.ID, owner.ID)

	// The placement is a DIG LEG's: a compound child carrying the bin it is
	// parking in a shuffle slot.
	svc := newBinSvc(db)
	arriving := binAt(t, db, "BSDIG-ARRIVE", slots[0])
	digParent := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "reshuffling" })
	digLeg := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = "in_transit"
		o.ParentOrderID = &digParent.ID
	})
	testdb.ClaimBinForTest(t, db, arriving.ID, digLeg.ID)
	_, err := svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, digLeg.ID)
	testutil.MustNoErr(t, err, "ApplyArrival")

	got := svc.BurialShadowTally()
	if got.DigUncovered != 1 {
		t.Fatalf("tally = %+v, want DigUncovered=1 — a dig's placement never consults the selector, "+
			"so it is a gap to size and not a defect to chase", got)
	}
	if got.Bypass != 0 {
		t.Fatalf("tally = %+v, want Bypass=0 — filing the known gap as a bypass would keep the "+
			"should-be-zero permanently non-zero, which retires it as a signal", got)
	}
}

// TestBurialShadow_TerminalHolderIsNotAHold — a hold whose order is terminal is
// not a hold. The terminal chokepoint releases it in the same transaction as the
// status write, so a row that outlives its order is a leak, not a wait — and
// counting one would inflate the benefit side with burials nobody was waiting on.
func TestBurialShadow_TerminalHolderIsNotAHold(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := newBinSvc(db)
	slots := burialLane(t, db, "BSTERM", 3)

	held := binAt(t, db, "BSTERM-HELD", slots[2])
	holder := softHold(t, db, held, time.Hour)
	// Take the holder terminal WITHOUT releasing the row, which is the only state
	// this filter can be tested against: the production chokepoint would have
	// released it, and the janitors reap it within a sweep.
	_, err := db.Exec(`UPDATE orders SET status='cancelled' WHERE id=$1`, holder.ID)
	testutil.MustNoErr(t, err, "terminalize holder")

	arriving := binAt(t, db, "BSTERM-ARRIVE", slots[0])
	_, err = svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, 0)
	testutil.MustNoErr(t, err, "ApplyArrival")

	if got := svc.BurialShadowTally(); got.Soft != 0 || got.Bypass != 0 {
		t.Fatalf("tally = %+v, want 0 — a terminal order's leftover row is a leak for the reaper, "+
			"not somebody waiting for a bin", got)
	}
}

// TestBurialShadow_CannotRefuseThePlacement IS THE MUTATION THAT MATTERS.
//
// The instrument's whole licence is that it changes nothing. So: make the
// predicate maximally true — every slot behind the placement holds a spoken-for
// bin, one of each class — and assert the arrival is byte-identical to an
// arrival into an empty lane. Bin moved, claim released, status set, no error.
//
// The tally assertion is not decoration: without it the test would also pass if
// the predicate never fired at all, which is the one way this could look safe
// and prove nothing.
func TestBurialShadow_CannotRefuseThePlacement(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := newBinSvc(db)
	slots := burialLane(t, db, "BSNOREF", 4)

	soft := binAt(t, db, "BSNOREF-SOFT", slots[2])
	softHold(t, db, soft, 90*time.Minute)
	hard := binAt(t, db, "BSNOREF-HARD", slots[3])
	owner := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
	testdb.ClaimBinForTest(t, db, hard.ID, owner.ID)

	arriving := binAt(t, db, "BSNOREF-ARRIVE", slots[0])
	mover := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
	testdb.ClaimBinForTest(t, db, arriving.ID, mover.ID)

	evicted, err := svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, mover.ID)
	testutil.MustNoErr(t, err, "ApplyArrival over a fully encumbered lane must still succeed")
	if len(evicted) > 0 {
		t.Error("evicted = true, want false — the destination was empty")
	}

	landed, gErr := db.GetBin(arriving.ID)
	testutil.MustNoErr(t, gErr, "reload arriving bin")
	if landed.NodeID == nil || *landed.NodeID != slots[1].ID {
		t.Fatalf("bin NodeID = %v, want %d — the instrument refused a placement, which it must "+
			"never be able to do: it runs after the arrival commits and returns nothing",
			landed.NodeID, slots[1].ID)
	}
	if landed.ClaimedBy != nil {
		t.Errorf("ClaimedBy = %v, want nil — arrival releases the claim whether or not it buried anything", landed.ClaimedBy)
	}
	if landed.Status != "available" {
		t.Errorf("Status = %q, want available", landed.Status)
	}

	if got := svc.BurialShadowTally(); got.Soft+got.Bypass != 2 {
		t.Fatalf("tally = %+v, want 2 events — if the predicate did not fire, this test proves "+
			"nothing about the instrument being unable to refuse", got)
	}
}

// TestBurialShadow_DigLegClassifiedFromCallerNotBinClaim pins that a dig leg is
// known from the caller's order, not from bins.claimed_by: compound legs
// overlap claims (each claims its bin in its hand, ClaimCompoundLegBinTx), so
// a leg's placement reads a sibling's id, or 0 once a claim ahead is cleared.
// Here the arriving bin is claimed by nobody, as on the rig.
//
// Scar: one reshuffle leg's placement reported DIG-UNCOVERED on one rig run
// and GUARD BYPASS on the next, differing only in whether the claim was cleared.
// MUTATION: resolve the placing order from bins.claimed_by again; this counts
// Bypass=1, DigUncovered=0.
func TestBurialShadow_DigLegClassifiedFromCallerNotBinClaim(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	slots := burialLane(t, db, "BSATTR", 4)

	hardBin := binAt(t, db, "BSATTR-HARD", slots[2])
	owner := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
	testdb.ClaimBinForTest(t, db, hardBin.ID, owner.ID)

	svc := newBinSvc(db)
	arriving := binAt(t, db, "BSATTR-ARRIVE", slots[0])
	digParent := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "reshuffling" })
	digLeg := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = "in_transit"
		o.ParentOrderID = &digParent.ID
	})

	// NO ClaimBinForTest on the arriving bin: this is the rig's shape, a dig
	// leg whose claim was already cleared by the time the arrival applied.
	_, err := svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, digLeg.ID)
	testutil.MustNoErr(t, err, "ApplyArrival")

	got := svc.BurialShadowTally()
	if got.DigUncovered != 1 {
		t.Fatalf("tally = %+v, want DigUncovered=1 — the placement is a dig leg whatever the "+
			"bin's claim says, and the caller knows which order it is", got)
	}
	if got.Bypass != 0 {
		t.Fatalf("tally = %+v, want Bypass=0 — counting the known gap here is what made the "+
			"expected-zero number unreadable on the rig", got)
	}
}

// TestBurialShadow_SoftHoldThatHardensLaterIsNotABypass pins that a hard
// claim's hold is dated from when it went hard (claimed_by is written at
// ConfirmForDispatch, before the fleet call), not from the holder's
// created_at: the guard walks past a soft reservation on purpose.
//
// Scar: in a sim run a holder created minutes earlier was still sourcing,
// soft, when the placer's destination resolved, and hard by the arrival, so
// the selector was accused of ignoring a hold it was designed to ignore.
func TestBurialShadow_SoftHoldThatHardensLaterIsNotABypass(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	slots := burialLane(t, db, "BSHARDEN", 4)
	svc := newBinSvc(db)

	buried := binAt(t, db, "BSHARDEN-HARD", slots[2])
	holder := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
	testdb.ClaimBinForTest(t, db, buried.ID, holder.ID)

	arriving := binAt(t, db, "BSHARDEN-ARRIVE", slots[0])
	placer := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
	testdb.ClaimBinForTest(t, db, arriving.ID, placer.ID)

	// The holder EXISTED an hour before the selector looked — but it was only
	// sourcing then, holding a soft reservation the guard ignores by design.
	_, err := db.Exec(`UPDATE orders SET created_at=$2 WHERE id=$1`,
		holder.ID, time.Now().Add(-time.Hour).UTC())
	testutil.MustNoErr(t, err, "backdate holder creation")
	resolveDestinationAt(t, db, placer.ID, time.Now().Add(-30*time.Minute))
	// Its claim HARDENED just now, half an hour after the selector had chosen.
	_, err = db.Exec(`UPDATE order_history SET created_at=$2
		WHERE order_id=$1 AND status IN ('dispatched','in_transit')`, holder.ID, time.Now().UTC())
	testutil.MustNoErr(t, err, "harden the claim after the resolve")

	_, err = svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, placer.ID)
	testutil.MustNoErr(t, err, "ApplyArrival")

	got := svc.BurialShadowTally()
	if got.Churn != 1 || got.Bypass != 0 {
		t.Fatalf("tally = %+v, want Churn=1 Bypass=0 — the hold was SOFT when the selector looked "+
			"and the guard is built to walk past a soft hold, so dating it by the holder's creation "+
			"accuses the selector of ignoring what it was designed to ignore", got)
	}
}

// TestC2bPin_ADigPastAGrantedMouthIsItsOwnClass pins DIG PAST GRANT, a
// should-be-zero of its own: the placer's slot in the lane was bound first, a
// dig in that lane was born after, and its leg's bin is the one the placement
// buries. The placer did what the selector said; the dig's planner could have
// seen the grant. It is neither a bypass nor churn.
// MUTATION: drop the dig-past-grant arm from noteHardBurial; the event files as
// churn, the leg's claim having come after the bind.
func TestC2bPin_ADigPastAGrantedMouthIsItsOwnClass(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	slots := burialLane(t, db, "BSGRANT", 4)
	svc := newBinSvc(db)

	bound := time.Now().Add(-time.Hour)
	arriving := binAt(t, db, "BSGRANT-ARRIVE", slots[0])
	placer := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
	testdb.ClaimBinForTest(t, db, arriving.ID, placer.ID)
	resolveDestinationAt(t, db, placer.ID, bound)

	buried := binAt(t, db, "BSGRANT-LEG", slots[2])
	dig := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "reshuffling" })
	leg := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = "in_transit"
		o.ParentOrderID = &dig.ID
	})
	_, err := db.Exec(`UPDATE orders SET created_at = $2 WHERE id = $1`, leg.ID, bound.Add(27*time.Second).UTC())
	testutil.MustNoErr(t, err, "the dig is born after the bind")
	testdb.ClaimBinForTest(t, db, buried.ID, leg.ID)
	commitOrderToFleetAt(t, db, leg.ID, bound.Add(40*time.Second))

	_, err = svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, placer.ID)
	testutil.MustNoErr(t, err, "ApplyArrival")

	got := svc.BurialShadowTally()
	if got.DigPastGrant != 1 || got.Bypass != 0 || got.Churn != 0 {
		t.Fatalf("tally = %+v, want DigPastGrant=1 Bypass=0 Churn=0: the dig was born after the "+
			"placer's slot was bound, so its planner could have seen the grant", got)
	}
}

// TestBurialShadow_AnUndatedBypassIsCountedApart: a placer with no moment to
// compare stays in the loud bucket, and says how many of it are undated (F4).
func TestBurialShadow_AnUndatedBypassIsCountedApart(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	slots := burialLane(t, db, "BSUNDATED", 4)
	svc := newBinSvc(db)
	buried := binAt(t, db, "BSUNDATED-HARD", slots[2])
	holder := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
	testdb.ClaimBinForTest(t, db, buried.ID, holder.ID)
	arriving := binAt(t, db, "BSUNDATED-ARRIVE", slots[0])
	// Born `staged`: no selector stamp, and no dispatched or in_transit row (the
	// birth row is the order's status), so nothing dates its look.
	placer := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "staged" })
	testdb.ClaimBinForTest(t, db, arriving.ID, placer.ID)

	_, err := svc.ApplyArrival(arriving.ID, slots[1].ID, false, nil, placer.ID)
	testutil.MustNoErr(t, err, "ApplyArrival")
	got := svc.BurialShadowTally()
	if got.Bypass != 1 || got.BypassUndated != 1 {
		t.Fatalf("tally = %+v, want Bypass=1 BypassUndated=1", got)
	}
}
