//go:build docker

package dispatch

import (
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
)

// TestC2aPin_AFullOnACarrierItsPartMayNotRideIsStoredHeld holds the store
// door's judgement of a full by what it is: a full on a carrier its part may
// not ride (payload_bin_types, BinTypeRule.Permits) is stored, with the bin's
// containment marker set (bins.quality_hold) naming the rule it broke, so every
// finder passes it by until a person clears it. The full leaves the press as a
// move (the Edge sends a move, not a store). The same full moved to a node that
// is not storage waits under finder-carrier-refused and is not held.
//
// Scar: a press whose carrier changes fills the outgoing part into the incoming
// carriers on its positions; the finder refused the move out, and the move
// waited "for material" with the full standing on the position it had to leave.
func TestC2aPin_AFullOnACarrierItsPartMayNotRideIsStoredHeld(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupTestData(t, db)
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "NGRP type")

	market := &nodes.Node{Name: "C2AP-MKT", IsSynthetic: true, NodeTypeID: &grpType.ID, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(market), "create the market")
	for i := 1; i <= 2; i++ {
		s := &nodes.Node{Name: fmt.Sprintf("C2AP-MKT-%d", i), Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(s), "create a market slot")
		testutil.MustNoErr(t, db.SetNodeParent(s.ID, market.ID), "parent the slot")
	}
	press := &nodes.Node{Name: "C2AP-PRESS", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(press), "create the press position")

	// The part rides DEFAULT only; the bin at the press is a carrier it is not listed for.
	listed, err := db.GetBinTypeByCode("DEFAULT")
	testutil.MustNoErr(t, err, "DEFAULT bin type")
	wrong := &bins.BinType{Code: "C2AP-OTHER"}
	testutil.MustNoErr(t, db.CreateBinType(wrong), "create the other carrier")
	part := &payloads.Payload{Code: "C2AP-PART"}
	testutil.MustNoErr(t, db.CreatePayload(part), "create the part")
	testutil.MustNoErr(t, db.SetPayloadBinTypes(part.ID, []int64{listed.ID}), "the part rides DEFAULT only")

	// A full: the part is on the bin's manifest, confirmed. CreateBin alone
	// leaves payload_code blank, an empty carrier, which a move relocates
	// unjudged (finder.go).
	full := &bins.Bin{BinTypeID: wrong.ID, Label: "C2AP-FULL", NodeID: &press.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(full), "the bin on the wrong carrier")
	testutil.MustNoErr(t, db.SetBinManifest(full.ID, `{"items":[]}`, part.Code, 100), "fill it with the part")
	testutil.MustNoErr(t, db.ConfirmBinManifest(full.ID, ""), "confirm the fill")

	d, emitter := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	d.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{
		OrderUUID: "c2ap-out", OrderType: OrderTypeMove, PayloadCode: part.Code,
		SourceNode: press.Name, DeliveryNode: market.Name, Quantity: 1,
	})
	if len(emitter.failed) > 0 {
		t.Fatalf("the full's move out of the press was refused (%s): the ruling stores it", emitter.failed[0].errorCode)
	}

	out, err := db.GetOrderByUUID("c2ap-out")
	testutil.MustNoErr(t, err, "read the move back")
	if out.Status == protocol.StatusQueued || protocol.IsTerminal(out.Status) {
		t.Errorf("the move out of the press is %s under %q (%q); the full has to leave the press",
			out.Status, out.QueueCause, out.QueueReason)
	}
	held, by, err := db.BinQualityHold(full.ID)
	testutil.MustNoErr(t, err, "read the bin's hold marker")
	if !held {
		t.Errorf("a %s full on carrier %s (its part rides %s only) went into storage with no containment "+
			"marker: it stands there as ordinary stock", part.Code, wrong.Code, listed.Code)
	} else if !strings.Contains(by, "carrier-rule") || !strings.Contains(by, part.Code) || !strings.Contains(by, wrong.Code) {
		t.Errorf("the bin is held by %q, which does not name the carrier rule it broke", by)
	}

	// The same kind of full moved to a node that is not storage: judged, and the
	// wait names the carrier rule (finder-carrier-refused).
	press2 := &nodes.Node{Name: "C2AP-PRESS2", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(press2), "create a second press position")
	elsewhere := &nodes.Node{Name: "C2AP-ELSEWHERE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(elsewhere), "create a node that is not storage")
	full2 := &bins.Bin{BinTypeID: wrong.ID, Label: "C2AP-FULL2", NodeID: &press2.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(full2), "the second bin on the wrong carrier")
	testutil.MustNoErr(t, db.SetBinManifest(full2.ID, `{"items":[]}`, part.Code, 100), "fill it with the part")
	testutil.MustNoErr(t, db.ConfirmBinManifest(full2.ID, ""), "confirm the fill")
	d.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{
		OrderUUID: "c2ap-elsewhere", OrderType: OrderTypeMove, PayloadCode: part.Code,
		SourceNode: press2.Name, DeliveryNode: elsewhere.Name, Quantity: 1,
	})
	other, err := db.GetOrderByUUID("c2ap-elsewhere")
	testutil.MustNoErr(t, err, "read the second move back")
	if other.Status != protocol.StatusQueued || other.QueueCause != "finder-carrier-refused" {
		t.Errorf("a move of the full to a node that is not storage is %s under %q, want queued under %q",
			other.Status, other.QueueCause, "finder-carrier-refused")
	}
	if held2, _, err := db.BinQualityHold(full2.ID); err != nil || held2 {
		t.Errorf("the full moved to a node that is not storage was held (%v, %v): only the store door holds", held2, err)
	}
}
