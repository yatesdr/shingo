package store

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/release"
)

// TestOrder_ReleaseWaits: an order row says that a person's release of it is
// remembered and has not gone, which is what every place that draws or takes a
// RELEASE reads (Order.ReleaseWaits): one at its position's wait, that the
// intent worker will send. Nothing else is pressed and waiting.
func TestOrder_ReleaseWaits(t *testing.T) {
	t.Parallel()
	node, facts := int64(7), release.Facts{Purposes: []string{string(release.PurposeReady), string(release.PurposeToolingDone)}}
	pressed := release.Intent{StationWait: 0, Purpose: release.PurposeReady, Origin: release.OriginStationOrder, PressedAt: time.Now()}
	with := func(f func(in *release.Intent)) release.Intent { in := pressed; f(&in); return in }
	for _, c := range []struct {
		name   string
		intent release.Intent
		status string
		wait   int
		kind   string
		node   *int64
		want   bool
	}{
		{"pressed, not gone", pressed, "staged", 0, protocol.WaitKindStation, &node, true},
		{"pressed before the time was kept", with(func(in *release.Intent) { in.PressedAt = time.Time{} }), "staged", 0, protocol.WaitKindStation, &node, true},
		{"gone", with(func(in *release.Intent) { in.SentAt = "x" }), "staged", 0, protocol.WaitKindStation, &node, false},
		{"the station's own", with(func(in *release.Intent) { in.System = true }), "staged", 0, protocol.WaitKindStation, &node, false},
		{"a creation's, standing", with(func(in *release.Intent) { in.Standing = true }), "staged", 0, protocol.WaitKindStation, &node, false},
		{"pressed for another wait", pressed, "staged", 1, protocol.WaitKindStation, &node, false},
		{"that wait is another decision's now", with(func(in *release.Intent) { in.Purpose = release.PurposeSwap }), "staged", 0, protocol.WaitKindStation, &node, false},
		{"the robot is still on its way", pressed, "in_transit", 0, protocol.WaitKindStation, &node, false},
		{"at a wait Core releases", pressed, "staged", 0, protocol.WaitKindLane, &node, false},
		{"an order at no position, which no worker sends", pressed, "staged", 0, protocol.WaitKindStation, nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			id, err := db.CreateOrder("uuid-a", "complex", c.node, false, 1, "", "", "", protocol.Height{}, false, "WIDGET", "", "")
			testutil.MustNoErr(t, err, "create")
			testutil.MustNoErr(t, db.UpdateOrderStatus(id, c.status), "status")
			raw, err := c.intent.Encode()
			testutil.MustNoErr(t, err, "encode the intent")
			enc, err := facts.Encode()
			testutil.MustNoErr(t, err, "encode the facts")
			_, err = db.Exec(`UPDATE orders SET station_wait = ?, wait_kind = ?, release_intent = ?, release_facts = ? WHERE id = ?`, c.wait, c.kind, raw, enc, id)
			testutil.MustNoErr(t, err, "the row")
			one, err := db.GetOrder(id)
			testutil.MustNoErr(t, err, "read")
			list, err := db.ListOrders()
			testutil.MustNoErr(t, err, "list")
			if one.ReleaseWaits != c.want || len(list) != 1 || list[0].ReleaseWaits != c.want {
				t.Errorf("the row reads %v and the list %+v, want %v", one.ReleaseWaits, list, c.want)
			}
		})
	}
}
