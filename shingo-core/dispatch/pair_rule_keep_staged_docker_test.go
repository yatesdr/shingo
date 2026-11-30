//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
)

// A supply that empties a staging node and refills it, the shape the
// step-aware occupancy (binsAtStep) is pinned on. Helpers are
// pair_rule_helpers_docker_test.go's.

// ── the clear-and-restage pair ───────────────────────────────────────────────

// TestPairRule_KeepStagedCombinedPairIsOneJob: a supply that collects the bin
// standing on inbound staging, returns it to the market, fetches a new carrier,
// stages it, waits and delivers, and its evac, go together or not at all. It
// pins binsAtStep for any plan that empties a node and refills it (the steps
// are literals): the relay rule and the slot claim judge staging as it will
// stand at the step, not as it stands now. "new carrier dry" is coverage
// (neither goes, neither holds anything); "both source, two payloads" makes a
// step that judged the wrong bin by payload fail.
//
// Scar: the relay rule once read the kept bin as a real source and missed every
// pass, and ConfirmSlotClaim refused the slot the kept bin stood on; the supply
// wedged on its own with its evac held behind it.
func TestPairRule_KeepStagedCombinedPairIsOneJob(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		prefix string
		dry    bool
		twoPay bool
	}{
		{"both source", "PR31A", false, false},
		{"new carrier dry", "PR31B", true, false},
		{"both source, two payloads", "PR31C", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			sd := testdb.SetupStandardData(t, db)
			d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
			market := prNode(t, db, tc.prefix+"-MARKET")
			newSrc := prNode(t, db, tc.prefix+"-NEW-SRC")
			inStage := prNode(t, db, tc.prefix+"-IN-STAGE")
			outDest := prNode(t, db, tc.prefix+"-OUT")
			prResident(t, db, inStage, sd.BinType.ID, sd.Payload.Code, tc.prefix+"-KEPT")
			prResident(t, db, sd.LineNode, sd.BinType.ID, sd.Payload.Code, tc.prefix+"-OLD")
			newPay, newAt := sd.Payload.Code, newSrc
			fetch := prPick(newSrc.Name)
			if tc.twoPay {
				// The new carrier is another part, named on its own pickup, from a node
				// group, as a market is (a concrete source is
				// TestWiden_AsksASupplyPickupForItsOwnPart's).
				newPay = tc.prefix + "-NEWPART"
				testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: newPay, UOPCapacity: 100}), "new payload")
				grpType, err := db.GetNodeTypeByCode("NGRP")
				testutil.MustNoErr(t, err, "NGRP type")
				grp := &nodes.Node{Name: tc.prefix + "-NEW-GRP", Enabled: true, IsSynthetic: true, NodeTypeID: &grpType.ID}
				testutil.MustNoErr(t, db.CreateNode(grp), "new-carrier group")
				newAt = &nodes.Node{Name: tc.prefix + "-NEW-SLOT", Enabled: true, ParentID: &grp.ID}
				testutil.MustNoErr(t, db.CreateNode(newAt), "new-carrier slot")
				fetch = prPick(grp.Name)
				fetch.PayloadCode = newPay
				// A group pickup needs the resolver the base table's dispatcher
				// goes without.
				d, _ = newTestDispatcherWithResolver(t, db)
			}
			if !tc.dry {
				testdb.CreateBinAtNode(t, db, newPay, newAt.ID, tc.prefix+"-NEW")
			}
			supplyUUID, evacUUID := tc.prefix+"-supply", tc.prefix+"-evac"
			prSubmitLeg(d, supplyUUID, evacUUID, sd.Payload.Code, sd.LineNode.Name,
				prPick(inStage.Name), prDrop(market.Name), fetch, prDropExcl(inStage.Name),
				prWait(""), prPick(inStage.Name), prDrop(sd.LineNode.Name))
			prSubmitLeg(d, evacUUID, supplyUUID, sd.Payload.Code, sd.LineNode.Name,
				prWait(sd.LineNode.Name), prPick(sd.LineNode.Name), prDrop(outDest.Name))

			prScanPass(t, d, db, evacUUID, supplyUUID)

			s, e := prReloadUUID(t, db, supplyUUID), prReloadUUID(t, db, evacUUID)
			if !tc.dry {
				if s.VendorOrderID == "" || e.VendorOrderID == "" {
					t.Fatalf("the clear-and-restage pair did not go in one pass: supply %q/%q (%q), evac %q/%q (%q)",
						s.Status, s.QueueCause, s.QueueReason, e.Status, e.QueueCause, e.QueueReason)
				}
				return
			}
			if s.VendorOrderID != "" || e.VendorOrderID != "" {
				t.Fatalf("a clear-and-restage leg went with the new carrier dry: supply %q, evac %q",
					s.VendorOrderID, e.VendorOrderID)
			}
			for _, o := range []*orders.Order{s, e} {
				prAssertHoldsNothing(t, db, o, "a leg of a parked clear-and-restage pair")
			}
		})
	}
}
