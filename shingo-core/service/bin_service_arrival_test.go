//go:build docker

package service

import (
	"errors"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// TestApplyArrival pins BinService.ApplyArrival's two branches, staged and
// unstaged, each releasing the claim.
func TestApplyArrival(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := newBinSvc(db)

	bt := &bins.BinType{Code: "AB-BT", Description: "tote"}
	db.CreateBinType(bt)

	startNode := &nodes.Node{Name: "AB-START", Enabled: true}
	db.CreateNode(startNode)

	cases := []struct {
		name      string
		staged    bool
		expiresAt *time.Time
		wantStat  domain.BinStatus
	}{
		{"unstaged arrival", false, nil, "available"},
		{
			"staged arrival",
			true,
			func() *time.Time { tt := time.Now().Add(2 * time.Hour); return &tt }(),
			"staged",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Per-case destination so one case's arrival doesn't leave a bin
			// that the next case's arrival would (correctly) evict.
			destNode := &nodes.Node{Name: "AB-DEST-" + tc.name, Enabled: true}
			testutil.MustNoErr(t, db.CreateNode(destNode), "create dest node")
			bin := &bins.Bin{BinTypeID: bt.ID, Label: "AB-" + tc.name, NodeID: &startNode.ID, Status: "available"}
			testutil.MustNoErr(t, db.CreateBin(bin), "create bin")
			// Claim so we can verify ApplyArrival releases it.
			claimer := testdb.CreateOrder(t, db)
			testdb.ClaimBinForTest(t, db, bin.ID, claimer.ID)

			// placedByOrder is the claimer, as every production caller passes: the
			// unclaim is owner-scoped, so an order clears only its own claim.
			evicted, err := svc.ApplyArrival(bin.ID, destNode.ID, tc.staged, tc.expiresAt, claimer.ID)
			testutil.MustNoErr(t, err, "ApplyArrival")
			if len(evicted) > 0 {
				t.Errorf("evicted = true, want false (arrival onto an empty destination must not evict)")
			}

			got, _ := db.GetBin(bin.ID)
			if got.NodeID == nil || *got.NodeID != destNode.ID {
				t.Errorf("NodeID = %v, want %d", got.NodeID, destNode.ID)
			}
			if got.ClaimedBy != nil {
				t.Errorf("ClaimedBy = %v, want nil after arrival", got.ClaimedBy)
			}
			if got.Status != tc.wantStat {
				t.Errorf("Status = %q, want %q", got.Status, tc.wantStat)
			}
			if tc.staged {
				if got.StagedAt == nil {
					t.Error("StagedAt should be set when staged=true")
				}
				if tc.expiresAt != nil {
					if got.StagedExpiresAt == nil {
						t.Error("StagedExpiresAt should be set when expiresAt provided")
					} else {
						// Compare to within a second to allow for round-trip precision.
						diff := got.StagedExpiresAt.Sub(*tc.expiresAt)
						if diff < -time.Second || diff > time.Second {
							t.Errorf("StagedExpiresAt = %v, want ~%v", got.StagedExpiresAt, tc.expiresAt)
						}
					}
				}
			} else {
				if got.StagedAt != nil {
					t.Errorf("StagedAt = %v, want nil for unstaged", got.StagedAt)
				}
				if got.StagedExpiresAt != nil {
					t.Errorf("StagedExpiresAt = %v, want nil for unstaged", got.StagedExpiresAt)
				}
			}
		})
	}
}

// TestApplyArrival_EvictsStaleGhostOnOccupiedPhysicalNode pins that a delivery
// onto a physical node Core records as holding a different bin proves that
// record a stale ghost (a delivery cannot complete onto an occupied slot):
// ApplyArrival places the arriving bin, evicts the ghost to _TRANSIT with an
// anomaly mark and returns its id, rather than refusing the newcomer. This is
// the dead-claim case, the only one where the claim is cleared too.
//
// Scar: an eviction that left no trace on its victim let a Springfield
// carrier's journal name an order from the night before; the caller now
// writes each evicted bin's own audit row (engine.noteEvictedGhosts).
func TestApplyArrival_EvictsStaleGhostOnOccupiedPhysicalNode(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := newBinSvc(db)

	bt := &bins.BinType{Code: "F-BT", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")
	transit, err := db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "lookup _TRANSIT (migration v15)")

	startNode := &nodes.Node{Name: "F-START", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(startNode), "create start node")
	destNode := &nodes.Node{Name: "F-DEST", Enabled: true} // physical: IsSynthetic false
	testutil.MustNoErr(t, db.CreateNode(destNode), "create dest node")

	// Stale ghost: shingo records it at the destination, holding a DEAD claim —
	// its order already went terminal, so nothing is coming back for this bin.
	// That is what makes it an orphan the operator must recover, and it is the
	// only case in which the eviction may clear ownership. The live-holder case
	// is the opposite contract and has its own test below.
	ghost := &bins.Bin{BinTypeID: bt.ID, Label: "F-GHOST", NodeID: &destNode.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(ghost), "create ghost bin")
	ghostOrder := testdb.CreateOrder(t, db)
	testdb.ClaimBinForTest(t, db, ghost.ID, ghostOrder.ID)
	if _, err := db.Exec(`UPDATE orders SET status='confirmed' WHERE id=$1`, ghostOrder.ID); err != nil {
		t.Fatalf("terminalize ghost holder: %v", err)
	}

	// Arriving bin: the real, RDS-verified bin being delivered.
	arriving := &bins.Bin{BinTypeID: bt.ID, Label: "F-ARRIVING", NodeID: &startNode.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(arriving), "create arriving bin")
	arrivingOrder := testdb.CreateOrder(t, db)
	testdb.ClaimBinForTest(t, db, arriving.ID, arrivingOrder.ID)

	evicted, err := svc.ApplyArrival(arriving.ID, destNode.ID, false, nil, arrivingOrder.ID)
	testutil.MustNoErr(t, err, "ApplyArrival")
	// The ids of what was displaced, not just that something was: the caller
	// writes each evicted bin's own audit row.
	if len(evicted) != 1 || evicted[0] != ghost.ID {
		t.Fatalf("evicted = %v, want exactly [%d] (the occupied destination's stale ghost, by id)",
			evicted, ghost.ID)
	}

	// The arriving bin took the slot, unclaimed.
	gotArr, _ := db.GetBin(arriving.ID)
	if gotArr.NodeID == nil || *gotArr.NodeID != destNode.ID {
		t.Errorf("arriving NodeID = %v, want %d (newcomer must be placed, never rejected)", gotArr.NodeID, destNode.ID)
	}
	if gotArr.ClaimedBy != nil {
		t.Errorf("arriving ClaimedBy = %v, want nil", gotArr.ClaimedBy)
	}

	// The ghost was evicted to _TRANSIT, unclaimed, with anomaly_at set.
	gotGhost, _ := db.GetBin(ghost.ID)
	if gotGhost.NodeID == nil || *gotGhost.NodeID != transit.ID {
		t.Errorf("ghost NodeID = %v, want %d (_TRANSIT)", gotGhost.NodeID, transit.ID)
	}
	if gotGhost.ClaimedBy != nil {
		t.Errorf("ghost ClaimedBy = %v, want nil — its holder is terminal, so the claim is dead "+
			"and clearing it is what surfaces the bin in ListAnomalies", gotGhost.ClaimedBy)
	}
	if gotGhost.AnomalyAt == nil {
		t.Error("ghost AnomalyAt = nil, want set")
	}

	// And it surfaces in the operator anomaly list.
	anomalies, err := svc.ListAnomalies()
	testutil.MustNoErr(t, err, "ListAnomalies")
	found := false
	for _, b := range anomalies {
		if b.ID == ghost.ID {
			found = true
		}
	}
	if !found {
		t.Error("evicted ghost not in ListAnomalies — operator can't recover it")
	}
}

// TestLanding_ABinBroughtBackIsNoLongerLost pins what the anomaly stamp
// means on a bin that stands on a node: its count is in doubt. A bin whose order
// ended in the air is stamped as lost; the order that brings it back ends that,
// as the hand's move and the watch's placement do. A bin stamped for its count
// before the lift keeps the stamp to its new node, also through such an end, and
// so does one stamped after its last lift that moves with no lift recorded.
func TestLanding_ABinBroughtBackIsNoLongerLost(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := newBinSvc(db)
	for name, inDoubt := range map[string]bool{"LOST": false, "RECOUNT": true, "NEVER-LIFTED": true} {
		from, to := &nodes.Node{Name: "F-BACK-" + name + "-1", Enabled: true}, &nodes.Node{Name: "F-BACK-" + name + "-2", Enabled: true}
		testutil.MustNoErr(t, errors.Join(db.CreateNode(from), db.CreateNode(to)), "two nodes")
		bin := testdb.CreateBinAtNode(t, db, "PART-BACK", from.ID, "F-BACK-"+name)
		if inDoubt {
			_, err := db.Exec(`UPDATE bins SET anomaly_at=NOW() - interval '1 hour' WHERE id=$1`, bin.ID)
			testutil.MustNoErr(t, err, "put its count in doubt")
		}
		if name == "NEVER-LIFTED" {
			_, err := db.Exec(`UPDATE bins SET last_lift_at=NOW() - interval '1 day' WHERE id=$1`, bin.ID)
			testutil.MustNoErr(t, err, "its last lift was before the stamp")
		} else {
			first := testdb.CreateOrder(t, db)
			testdb.ClaimBinForTest(t, db, bin.ID, first.ID)
			_, err := svc.Lift(bin.ID, PickupNotice{})
			testutil.MustNoErr(t, err, "the first order's robot lifts it")
			_, err = db.TerminalizeOrder(first.ID, protocol.StatusCancelled, "cancelled by operator")
			testutil.MustNoErr(t, err, "end the first order")
			testutil.MustNoErr(t, db.MarkBinAnomalyWithNote(bin.ID, "last seen near bay 4"), "the note of where its robot was")
		}
		if b, err := db.GetBin(bin.ID); err != nil || b.AnomalyAt == nil {
			t.Fatalf("%s: fixture: %+v, %v; want it stamped", name, b, err)
		}
		back := testdb.CreateOrder(t, db)
		testdb.ClaimBinForTest(t, db, bin.ID, back.ID)
		_, err := svc.ApplyMultiBinArrival(back.ID, []orders.BinArrivalInstruction{{BinID: bin.ID, ToNodeID: to.ID}})
		testutil.MustNoErr(t, err, "the order that brings it back sets it down")
		b, err := db.GetBin(bin.ID)
		testutil.MustNoErr(t, err, "read the bin")
		if b.NodeName != to.Name || (b.AnomalyAt != nil) != inDoubt || b.AnomalyNote != "" {
			t.Errorf("%s: brought back to %s with its anomaly stamp %v and the note %q; want it on %s, stamped: %v, no note",
				name, b.NodeName, b.AnomalyAt, b.AnomalyNote, to.Name, inDoubt)
		}
	}
}

// TestApplyArrival_SyntheticDestNotEvicted pins the exemption: a synthetic
// destination (LANE/NGRP/_TRANSIT) legitimately holds many bins, so an
// arrival there must not evict the existing occupants.
func TestApplyArrival_SyntheticDestNotEvicted(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := newBinSvc(db)

	bt := &bins.BinType{Code: "F-SYN-BT", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")

	start := &nodes.Node{Name: "F-SYN-START", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(start), "create start")
	syn := &nodes.Node{Name: "F-SYN-DEST", Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(syn), "create synthetic dest")

	occupant := &bins.Bin{BinTypeID: bt.ID, Label: "F-SYN-OCC", NodeID: &syn.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(occupant), "create occupant")
	arriving := &bins.Bin{BinTypeID: bt.ID, Label: "F-SYN-ARR", NodeID: &start.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(arriving), "create arriving")

	evicted, err := svc.ApplyArrival(arriving.ID, syn.ID, false, nil, 0)
	testutil.MustNoErr(t, err, "ApplyArrival")
	if len(evicted) > 0 {
		t.Error("evicted = true, want false (synthetic destinations hold many bins; no eviction)")
	}
	gotOcc, _ := db.GetBin(occupant.ID)
	if gotOcc.NodeID == nil || *gotOcc.NodeID != syn.ID {
		t.Errorf("occupant NodeID = %v, want %d (must stay; synthetic node not evicted)", gotOcc.NodeID, syn.ID)
	}
}

// TestApplyArrival_GhostEvictionKeepsALiveHolderClaim pins the ownership half
// of the eviction: "the slot was empty" is a fact about position, so a bin a
// live order claims (a robot may be carrying it) loses its position, keeps its
// claim and stays off the anomalies page.
//
// Scar: nulling the live claim made the carrier's arrival read as a teleport;
// the guard refused it and the bin stranded at _TRANSIT owned by nobody while
// the order confirmed a delivery it never made, twice in 76 s on the rig.
// MUTATION: restore the unconditional `claimed_by=NULL` in
// EvictStaleGhostBinsTx and the ClaimedBy assertion below fires.
func TestApplyArrival_GhostEvictionKeepsALiveHolderClaim(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := newBinSvc(db)

	bt := &bins.BinType{Code: "L-BT", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")
	transit, err := db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "lookup _TRANSIT")

	startNode := &nodes.Node{Name: "L-START", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(startNode), "create start node")
	destNode := &nodes.Node{Name: "L-DEST", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(destNode), "create dest node")

	// The occupant, claimed by an order that is STILL LIVE — the carrier.
	carried := &bins.Bin{BinTypeID: bt.ID, Label: "L-CARRIED", NodeID: &destNode.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(carried), "create carried bin")
	carrier := dispatchedHolder(t, db) // non-terminal: dispatched, the carrier is a committed robot
	testdb.ClaimBinForTest(t, db, carried.ID, carrier.ID)

	arriving := &bins.Bin{BinTypeID: bt.ID, Label: "L-ARRIVING", NodeID: &startNode.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(arriving), "create arriving bin")
	arrivingOrder := testdb.CreateOrder(t, db)
	testdb.ClaimBinForTest(t, db, arriving.ID, arrivingOrder.ID)

	evicted, err := svc.ApplyArrival(arriving.ID, destNode.ID, false, nil, arrivingOrder.ID)
	testutil.MustNoErr(t, err, "ApplyArrival")
	if len(evicted) == 0 {
		t.Fatal("evicted = false, want true — the occupied physical destination must still be reconciled")
	}

	got, _ := db.GetBin(carried.ID)
	// The POSITION is still evicted: that half of the contract is unchanged.
	if got.NodeID == nil || *got.NodeID != transit.ID {
		t.Errorf("carried NodeID = %v, want %d (_TRANSIT) — the position must still be corrected", got.NodeID, transit.ID)
	}
	if got.AnomalyAt == nil {
		t.Error("carried AnomalyAt = nil, want set — the position was wrong and that is worth a mark")
	}
	// THE ASSERTION THE OLD CODE FAILED.
	if got.ClaimedBy == nil {
		t.Fatalf("carried ClaimedBy = nil, want order %d — the eviction wiped a LIVE claim, which is "+
			"what made the holder's own arrival look like a teleport and stranded the bin (PLAN §R.5)", carrier.ID)
	}
	if *got.ClaimedBy != carrier.ID {
		t.Errorf("carried ClaimedBy = %d, want %d", *got.ClaimedBy, carrier.ID)
	}

	// And it is NOT an operator anomaly: a live order still owns it and is coming
	// back for it. Listing it would ask a human to recover a bin nothing lost.
	anomalies, err := svc.ListAnomalies()
	testutil.MustNoErr(t, err, "ListAnomalies")
	for _, b := range anomalies {
		if b.ID == carried.ID {
			t.Error("a bin with a live holder is on the anomalies page — it is owned, not orphaned")
		}
	}
}

// TestListAnomalies_SeesAStrayOnAnySyntheticNode pins that the anomaly list
// reads every synthetic node, not just _TRANSIT: a bin recorded unowned on a
// node group is a stray by construction. The fixture carries no anomaly_at,
// since the stamp is written only by paths that know they stranded something.
//
// Scar: on the rig a bin recorded unowned at a synthetic group node, with no
// stamp and no _TRANSIT row, appeared on no page and was handed out by no
// selector for a whole run.
func TestListAnomalies_SeesAStrayOnAnySyntheticNode(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := newBinSvc(db)

	bt := &bins.BinType{Code: "STRAY-BT", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")

	grp := &nodes.Node{Name: "STRAY-SYN-GROUP", Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create synthetic group")

	stray := &bins.Bin{BinTypeID: bt.ID, Label: "STRAY-BIN", NodeID: &grp.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(stray), "create stray bin")
	// Unclaimed and UNSTAMPED — no anomaly_at, exactly bin 37's shape.

	anomalies, err := svc.ListAnomalies()
	testutil.MustNoErr(t, err, "ListAnomalies")
	for _, b := range anomalies {
		if b.ID == stray.ID {
			return
		}
	}
	t.Errorf("a bin unclaimed on synthetic node %q is not on the anomalies page — nothing lists it, "+
		"no floor covers it, and no selector will hand it out, so it is stranded silently", grp.Name)
}

// TestApplyArrival_DoesNotClearAnotherOrdersClaim pins that an arrival's
// unclaim clears only the placing order's claim: a dig leg setting a blocker
// down in a parking slot must not clear the claim a demand holds on it.
//
// Scar: on the lane-stress rig a dig leg's arrival cleared a demand's claim on
// the blocker it parked (the unclaim was `WHERE id=$1`); the demand lifted its
// own bin unclaimed, its set-down never recorded, and the ledger check failed
// it at final delivery with its swap partner, twice in one window.
// MUTATION: drop the claimed_by predicate from helpers.PlaceBinTx's unclaim
// and the assertion fires.
func TestApplyArrival_DoesNotClearAnotherOrdersClaim(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := newBinSvc(db)

	bt := &bins.BinType{Code: "FC-BT", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")
	start := &nodes.Node{Name: "FC-START", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(start), "create start node")
	dest := &nodes.Node{Name: "FC-DEST", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create dest node")

	bin := &bins.Bin{BinTypeID: bt.ID, Label: "FC-BIN", NodeID: &start.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create bin")

	// THE DEMAND owns the bin. THE DIG LEG is putting it down. Two unrelated
	// orders, which is the whole fixture: a dig parks a blocker, and the bin it
	// parks is the most reachable one of its style in the group.
	demand := dispatchedHolder(t, db) // the owner is a committed robot
	digLeg := testdb.CreateOrder(t, db)
	testdb.ClaimBinForTest(t, db, bin.ID, demand.ID)

	if _, err := svc.ApplyArrival(bin.ID, dest.ID, false, nil, digLeg.ID); err != nil {
		t.Fatalf("ApplyArrival: %v", err)
	}

	got, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "reload the bin")

	// THE BIN IS PLACED EITHER WAY. The placement is not in question.
	if got.NodeID == nil || *got.NodeID != dest.ID {
		t.Fatalf("bin is at %v, want %d — the placement itself must be unaffected", got.NodeID, dest.ID)
	}
	// AND ITS OWNER STILL OWNS IT.
	if got.ClaimedBy == nil || *got.ClaimedBy != demand.ID {
		t.Fatalf("bin %d is claimed by %v after order %d placed it, want order %d. A handoff gives up "+
			"THIS order's claim, not whoever's is there: order %d never let go of this bin, and a bin "+
			"whose owner has been erased is one the delivery ledger cannot identify — which fails the "+
			"order, and its two-robot swap partner with it",
			bin.ID, got.ClaimedBy, digLeg.ID, demand.ID, demand.ID)
	}

	// AND THE PLACER'S OWN CLAIM IS STILL GIVEN UP, which is the half that must
	// not regress: scoping the unclaim must not turn into never unclaiming.
	own := &bins.Bin{BinTypeID: bt.ID, Label: "FC-OWN", NodeID: &start.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(own), "create the placer's own bin")
	dest2 := &nodes.Node{Name: "FC-DEST-2", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest2), "create second dest")
	testdb.ClaimBinForTest(t, db, own.ID, digLeg.ID)

	if _, err := svc.ApplyArrival(own.ID, dest2.ID, false, nil, digLeg.ID); err != nil {
		t.Fatalf("ApplyArrival for the placer's own bin: %v", err)
	}
	after, err := db.GetBin(own.ID)
	testutil.MustNoErr(t, err, "reload the placer's own bin")
	if after.ClaimedBy != nil {
		t.Errorf("the placing order's own claim survived its delivery (claimed_by = %v). A handoff IS "+
			"the end of that order's ownership, and a claim that outlives it blocks re-reservation "+
			"until the order terminalizes", after.ClaimedBy)
	}
}
