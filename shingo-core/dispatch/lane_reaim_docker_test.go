//go:build docker

package dispatch

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch/binresolver"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
)

// emptyCartAt stands an empty carrier (no payload code) of one bin type at
// the slot.
func emptyCartAt(t *testing.T, d *Dispatcher, btID, slotID int64, label string) *bins.Bin {
	t.Helper()
	var id int64
	testutil.MustNoErr(t, d.db.QueryRow(`INSERT INTO bins (bin_type_id, label, node_id, status)
		VALUES ($1, $2, $3, 'available') RETURNING id`, btID, label, slotID).Scan(&id), "empty cart "+label)
	b, err := d.db.GetBin(id)
	testutil.MustNoErr(t, err, "read the empty cart")
	return b
}

// sendPullFor sends a pull for cart from its slot to a line, as the scanner's
// hand does: soft hold, cart row, DispatchHand. An empty cart (no payload
// code) is sent for by an empty pull, a full one by a retrieve of its part.
// apply sets anything else on the order before it is written (a want). The
// pull stops at its lane's waiting spot.
func sendPullFor(t *testing.T, d *Dispatcher, cart *bins.Bin, slot *nodes.Node, uuid string,
	apply ...func(*orders.Order)) *orders.Order {
	t.Helper()
	db := d.db
	line := lineNode(t, db, uuid+"-LINE")
	pull := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID = uuid, "line-1"
		o.OrderType, o.SourceIntent = OrderTypeRetrieveEmpty, SourceIntentEmpty
		if cart.PayloadCode != "" {
			o.OrderType, o.SourceIntent, o.PayloadCode = OrderTypeRetrieve, SourceIntentFull, cart.PayloadCode
		}
		o.SourceNode, o.DeliveryNode, o.Status = slot.Name, line.Name, StatusPending
		for _, f := range apply {
			f(o)
		}
	})
	testutil.MustNoErr(t, d.binManifest.ReserveForDispatch(cart.ID, pull.ID), "the pull's soft hold")
	testdb.HoldCart(t, db, pull.ID, cart.ID)
	pull, err := db.GetOrder(pull.ID)
	testutil.MustNoErr(t, err, "reload the pull")
	if _, err := d.DispatchHand(pull, cart.ID, slot, line); err != nil {
		t.Fatalf("pull %s was not sent: %v", uuid, err)
	}
	pull, err = db.GetOrder(pull.ID)
	testutil.MustNoErr(t, err, "reload the sent pull")
	return pull
}

// TestReaim_CancellingTheFrontOrderReaimsTheWaitingPullAtTheFrontCart: two
// empty pulls sent for the two empties of one lane, front first; the second
// waits its turn at the waiting spot. The front order is cancelled before its robot
// lifts: nobody collects the front cart now, so the second pull's cart is no
// longer in turn and would wait for a dig. The pass re-aims the waiting pull
// at the front cart, the same kind of cart, and lets it in: its claim, its
// cart row and its pickup move to the front cart, and the deep cart is free.
//
// MUTATION: skip the re-aim in releaseRetrieveCandidate; the second pull
// keeps the deep cart and waits under lane-target-buried.
func TestReaim_CancellingTheFrontOrderReaimsTheWaitingPullAtTheFrontCart(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	groupID, _, front := gatedLane(t, db, "REAIM", "")
	deep, err := db.GetNodeByDotName("REAIM-S1")
	testutil.MustNoErr(t, err, "the deep slot")
	var btID int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_types (code) VALUES ('REAIM-BT') RETURNING id`).Scan(&btID),
		"bin type")
	frontCart := emptyCartAt(t, d, btID, front.ID, "REAIM-FRONT")
	deepCart := emptyCartAt(t, d, btID, deep.ID, "REAIM-DEEP")

	first := sendPullFor(t, d, frontCart, front, "reaim-first")
	second := sendPullFor(t, d, deepCart, deep, "reaim-second")
	if !IsGateStaged(second) {
		t.Fatalf("the second pull is not waiting at the spot (status %s, wait_index %d): the fixture "+
			"did not build the turn", second.Status, second.WaitIndex)
	}

	d.HandleOrderCancel(testEnvelope(), &protocol.OrderCancel{OrderUUID: first.EdgeUUID, Reason: "operator"})
	d.EvaluateGroupReleases(groupID)

	second, err = db.GetOrder(second.ID)
	testutil.MustNoErr(t, err, "reload the second pull")
	if cart := testdb.OnlyCart(t, second); cart == nil || *cart != frontCart.ID {
		t.Fatalf("the second pull carries cart %s, want the front cart %d: nobody collects the front "+
			"cart now, and the waiting pull is re-aimed at it (cause %q)", ptrText(cart), frontCart.ID, second.QueueCause)
	}
	if IsGateStaged(second) || second.SourceNode != front.Name {
		t.Errorf("the second pull: gate-staged=%v source=%s, want let in to pick at %s",
			IsGateStaged(second), second.SourceNode, front.Name)
	}
	fc, err := db.GetBin(frontCart.ID)
	testutil.MustNoErr(t, err, "the front cart")
	dc, err := db.GetBin(deepCart.ID)
	testutil.MustNoErr(t, err, "the deep cart")
	if fc.ClaimedBy == nil || *fc.ClaimedBy != second.ID || dc.ClaimedBy != nil {
		t.Errorf("claims: front by %s, deep by %s, want front by %d and deep free",
			ptrText(fc.ClaimedBy), ptrText(dc.ClaimedBy), second.ID)
	}
}

// ptrText prints an optional id.
func ptrText(p *int64) string {
	if p == nil {
		return "none"
	}
	return strconv.FormatInt(*p, 10)
}

// TestReaim_WhenAFullPullTakesTheFrontCartInEachShapeOfGroup:
// two full pulls for one lane's two carts of a part; the front order is
// cancelled while the second waits. In a one-lane group the waiting pull takes
// the front cart when a fresh pull of its demand would get it, partial or not,
// however it came. Elsewhere only when the cart's order ended without it and
// the rule would: FIFO a cart no newer, COST any. Else it keeps its cart and
// digs (TestStaleDig_GateOwnDig_DissolvesResummonsAndCompletes).
//
// MUTATION: empty pulls only: every case that wants the front keeps the deep
// cart. Any order row: two-lane carried-in takes it. No rule: FIFO-newer does.
func TestReaim_WhenAFullPullTakesTheFrontCartInEachShapeOfGroup(t *testing.T) {
	t.Parallel()
	held := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC) // the waiting pull's cart, loaded then
	for _, tc := range []struct {
		name, prefix, rule string        // rule "" is the default, FIFO
		frontAge           time.Duration // the front cart's load time, relative to held
		carriedIn          bool          // a later order carried the front cart into the lane
		twoLanes           bool          // a second, slotless lane: not one lane, so the stored rule runs
		partial            bool          // the front cart is a partial of the part, 40 of 100
		fullsOnly          bool          // the second pull feeds a window that takes only fulls
		wantFront          bool
	}{
		{name: "FIFO, the front cart is older", prefix: "RFIFO", frontAge: -time.Hour, twoLanes: true, wantFront: true},
		{name: "FIFO, the front cart is as old", prefix: "RSAME", twoLanes: true, wantFront: true},
		{name: "FIFO, the front cart is newer", prefix: "RNEWER", rule: binresolver.RetrieveFIFO, frontAge: time.Hour,
			twoLanes: true},
		{name: "FIFO, one lane, the front cart is older", prefix: "RFIFO1", frontAge: -time.Hour, wantFront: true},
		{name: "FIFO, one lane, the front cart is as old", prefix: "RSAME1", wantFront: true},
		{name: "FIFO, one lane, the front cart is newer", prefix: "RNEWER1", rule: binresolver.RetrieveFIFO,
			frontAge: time.Hour, wantFront: true},
		{name: "COST, the front cart is newer", prefix: "RCOST", rule: binresolver.RetrieveCOST, frontAge: time.Hour,
			wantFront: true},
		{name: "one lane, a later order carried the front cart in", prefix: "RFULLIN", frontAge: -time.Hour,
			carriedIn: true, wantFront: true},
		{name: "two lanes, a later order carried the front cart in", prefix: "RFULLIN2", frontAge: -time.Hour,
			carriedIn: true, twoLanes: true},
		{name: "one lane, a partial in front", prefix: "RPART", frontAge: -time.Hour, partial: true, wantFront: true},
		{name: "one lane, a partial in front, a pull for fulls only", prefix: "RPARTF", frontAge: -time.Hour,
			partial: true, fullsOnly: true},
		{name: "two lanes, a partial in front", prefix: "RPART2", frontAge: -time.Hour, partial: true, twoLanes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testdb.Open(t)
			d, _ := newTestDispatcherWithResolver(t, db)
			groupID, _, front := gatedLane(t, db, tc.prefix, "")
			if tc.twoLanes {
				_, err := nodes.AddLane(db.DB, groupID, tc.prefix+"-LANE2")
				testutil.MustNoErr(t, err, "the group's second lane")
			}
			if tc.rule != "" {
				testutil.MustNoErr(t, db.SetNodeProperty(groupID, binresolver.PropRetrieveAlgorithm, tc.rule),
					"the group's retrieve rule")
			}
			deep, err := db.GetNodeByDotName(tc.prefix + "-S1")
			testutil.MustNoErr(t, err, "the deep slot")
			testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: tc.prefix + "-P", UOPCapacity: 100}), "payload")
			frontCart := createTestBinAtNode(t, db, tc.prefix+"-P", front.ID, tc.prefix+"-FRONT")
			deepCart := createTestBinAtNode(t, db, tc.prefix+"-P", deep.ID, tc.prefix+"-DEEP")
			if tc.partial {
				_, err := db.Exec(`UPDATE bins SET uop_remaining = 40 WHERE id = $1`, frontCart.ID)
				testutil.MustNoErr(t, err, "the front cart, a partial")
			}
			for id, at := range map[int64]time.Time{frontCart.ID: held.Add(tc.frontAge), deepCart.ID: held} {
				_, err := db.Exec(`UPDATE bins SET loaded_at = $1 WHERE id = $2`, at, id)
				testutil.MustNoErr(t, err, "load time")
			}

			first := sendPullFor(t, d, frontCart, front, strings.ToLower(tc.prefix)+"-first")
			second := sendPullFor(t, d, deepCart, deep, strings.ToLower(tc.prefix)+"-second")
			if !IsGateStaged(second) {
				t.Fatalf("the second pull is not waiting at the spot (status %s, wait_index %d): the "+
					"fixture did not build the turn", second.Status, second.WaitIndex)
			}
			if tc.carriedIn { // the cancel's own pass asks the re-aim, so the row goes in first
				dock := lineNode(t, db, tc.prefix+"-DOCK")
				in := testdb.CreateOrder(t, db, func(o *orders.Order) {
					o.EdgeUUID, o.Status = strings.ToLower(tc.prefix)+"-in", StatusConfirmed
					o.SourceNode, o.DeliveryNode = dock.Name, front.Name
				})
				testdb.HoldCart(t, db, in.ID, frontCart.ID)
			}
			if tc.fullsOnly { // its line is a consume loader's window that takes no partial
				window, err := db.GetNodeByDotName(strings.ToLower(tc.prefix) + "-second-LINE")
				testutil.MustNoErr(t, err, "the second pull's line")
				loaderID, err := db.CreateLoader(store.Loader{Name: tc.prefix + "-UNLOADER", Role: loaders.RoleConsume,
					Layout: loaders.LayoutSharedWindow, Replenishment: "operator"})
				testutil.MustNoErr(t, err, "a consume loader")
				testutil.MustNoErr(t, db.UpsertLoaderHome(store.LoaderHome{LoaderID: loaderID, PositionNodeID: window.ID}),
					"its window at the line")
			}
			d.HandleOrderCancel(testEnvelope(), &protocol.OrderCancel{OrderUUID: first.EdgeUUID, Reason: "operator"})
			d.EvaluateGroupReleases(groupID)

			second, err = db.GetOrder(second.ID)
			testutil.MustNoErr(t, err, "reload the second pull")
			got := testdb.OnlyCart(t, second)
			if onFront := got != nil && *got == frontCart.ID; onFront != tc.wantFront {
				t.Fatalf("the second pull carries cart %s (front %d, deep %d), want the front cart %v: a full "+
					"pull takes the front cart in one lane when a fresh pull would get it, elsewhere only when "+
					"its order ended and the group's rule would take it (cause %q)", ptrText(got), frontCart.ID,
					deepCart.ID, tc.wantFront, second.QueueCause)
			}
			if tc.wantFront && (IsGateStaged(second) || second.SourceNode != front.Name) {
				t.Errorf("the second pull: gate-staged=%v source=%s, want let in to pick at %s",
					IsGateStaged(second), second.SourceNode, front.Name)
			}
			// The claims move together (store.ReaimHeldPickup, one transaction):
			// the cart the pull carries is claimed by it, the other by nobody.
			fc, err := db.GetBin(frontCart.ID)
			testutil.MustNoErr(t, err, "the front cart")
			dc, err := db.GetBin(deepCart.ID)
			testutil.MustNoErr(t, err, "the deep cart")
			mine, other := dc, fc
			if tc.wantFront {
				mine, other = fc, dc
			}
			if mine.ClaimedBy == nil || *mine.ClaimedBy != second.ID || other.ClaimedBy != nil {
				t.Errorf("claims: front by %s, deep by %s, want cart %d by %d and the other by nobody",
					ptrText(fc.ClaimedBy), ptrText(dc.ClaimedBy), mine.ID, second.ID)
			}
		})
	}
}

// TestReaim_AnEmptyPullTakesTheFrontCartOnlyAtTheHeightTheFinderTakes: two
// empty pulls for one lane's two empties, the second wanting 5 layers (40
// totes); the front order is cancelled while the second waits. The waiting pull
// is re-aimed at the front cart only when the empty finders, asked the pull's
// height, take it ahead of its own cart or level with it: the same rung or a
// better one (bins.EmptyFinderFirst). Else it keeps its cart.
//
// MUTATION: drop the height check from reaimAtFront's empty arm; every case
// re-aims, the shorter, the taller and tops & bottoms too.
func TestReaim_AnEmptyPullTakesTheFrontCartOnlyAtTheHeightTheFinderTakes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, prefix string
		front, held  int // totes on each cart, 8 a layer
		wantFront    bool
	}{
		{name: "the same height in front", prefix: "RHSAME", front: 40, held: 40, wantFront: true},
		{name: "the exact height in front of a taller cart", prefix: "RHEXACT", front: 40, held: 48, wantFront: true},
		{name: "a shorter cart in front", prefix: "RHSHORT", front: 16, held: 40},
		{name: "a taller cart in front", prefix: "RHTALL", front: 48, held: 40},
		{name: "tops & bottoms in front", prefix: "RHTB", front: 0, held: 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testdb.Open(t)
			d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
			groupID, _, front := gatedLane(t, db, tc.prefix, "")
			deep, err := db.GetNodeByDotName(tc.prefix + "-S1")
			testutil.MustNoErr(t, err, "the deep slot")
			var btID int64
			testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_types (code, totes_per_layer) VALUES ($1, 8) RETURNING id`,
				tc.prefix+"-BT").Scan(&btID), "bin type")
			frontCart := emptyCartAt(t, d, btID, front.ID, tc.prefix+"-FRONT")
			deepCart := emptyCartAt(t, d, btID, deep.ID, tc.prefix+"-DEEP")
			for id, n := range map[int64]int{frontCart.ID: tc.front, deepCart.ID: tc.held} {
				_, err := db.Exec(`UPDATE bins SET totes_on_cart = $1 WHERE id = $2`, n, id)
				testutil.MustNoErr(t, err, "totes on the cart")
			}

			first := sendPullFor(t, d, frontCart, front, strings.ToLower(tc.prefix)+"-first")
			second := sendPullFor(t, d, deepCart, deep, strings.ToLower(tc.prefix)+"-second",
				func(o *orders.Order) { o.Want = protocol.Layers(5) })
			if !IsGateStaged(second) {
				t.Fatalf("the second pull is not waiting at the spot (status %s, wait_index %d): the "+
					"fixture did not build the turn", second.Status, second.WaitIndex)
			}
			d.HandleOrderCancel(testEnvelope(), &protocol.OrderCancel{OrderUUID: first.EdgeUUID, Reason: "operator"})
			d.EvaluateGroupReleases(groupID)

			second, err = db.GetOrder(second.ID)
			testutil.MustNoErr(t, err, "reload the second pull")
			got := testdb.OnlyCart(t, second)
			if onFront := got != nil && *got == frontCart.ID; onFront != tc.wantFront {
				t.Fatalf("the second pull, wanting 5 layers (40 totes) and holding %d, carries cart %s (front "+
					"%d with %d totes, deep %d), want the front cart %v: it takes the front cart only where "+
					"the empty finders take it ahead of its own or level with it (cause %q)", tc.held,
					ptrText(got), frontCart.ID, tc.front, deepCart.ID, tc.wantFront, second.QueueCause)
			}
			fc, err := db.GetBin(frontCart.ID)
			testutil.MustNoErr(t, err, "the front cart")
			dc, err := db.GetBin(deepCart.ID)
			testutil.MustNoErr(t, err, "the deep cart")
			mine, other := dc, fc
			if tc.wantFront {
				mine, other = fc, dc
			}
			if mine.ClaimedBy == nil || *mine.ClaimedBy != second.ID || other.ClaimedBy != nil {
				t.Errorf("claims: front by %s, deep by %s, want cart %d by %d and the other by nobody",
					ptrText(fc.ClaimedBy), ptrText(dc.ClaimedBy), mine.ID, second.ID)
			}
		})
	}
}

// TestReaim_APullKeptOnItsBuriedCartSaysWhatItWaitsFor: a pull sent for a cart
// behind another part's cart, which nobody collects, waits at its group's spot
// (the re-aim takes no cart of another part). In a group whose only storage is
// that lane no dig can park the cart in front, so its wait reads as every other
// wait for a buried cart there does (buriedIn), not "Waiting for a slot".
func TestReaim_APullKeptOnItsBuriedCartSaysWhatItWaitsFor(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcherWithResolver(t, db)
	groupID, _, front := gatedLane(t, db, "RBAM", "")
	deep, err := db.GetNodeByDotName("RBAM-S1")
	testutil.MustNoErr(t, err, "the deep slot")
	for _, code := range []string{"RBAM-P", "RBAM-OTHER"} {
		testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: code, UOPCapacity: 100}), "payload "+code)
	}
	createTestBinAtNode(t, db, "RBAM-OTHER", front.ID, "RBAM-FRONT")
	cart := createTestBinAtNode(t, db, "RBAM-P", deep.ID, "RBAM-CART")
	pull := sendPullFor(t, d, cart, deep, "rbam-pull")
	d.EvaluateGroupReleases(groupID)
	pull, err = db.GetOrder(pull.ID)
	testutil.MustNoErr(t, err, "reload the pull")
	if !IsGateStaged(pull) {
		t.Fatalf("the pull is not waiting at the spot (status %s, wait_index %d)", pull.Status, pull.WaitIndex)
	}
	want := "Waiting for the carts in front of RBAM-P in lane RBAM-LANE to leave"
	if pull.QueueReason != want || pull.QueueCause != string(CauseLaneTargetBuried) ||
		pull.QueueCode != string(protocol.QueueStorageRearranging) {
		t.Errorf("the pull waits under %s / %s reading %q, want %s / %s reading %q: its cart is buried in "+
			"its group's only lane, and only the cart in front leaving ends the wait",
			pull.QueueCode, pull.QueueCause, pull.QueueReason, protocol.QueueStorageRearranging,
			CauseLaneTargetBuried, want)
	}
}
