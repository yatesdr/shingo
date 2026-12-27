package orders

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store"
)

// deliveryLog is an emitter that keeps, in the order they fired, a delivery's
// events: the delivered with what it carries, and the completion.
type deliveryLog struct {
	capturingEmitter
	fired []string
}

func (e *deliveryLog) EmitOrderDelivered(_ int64, _ string, _ protocol.OrderType, _, binID *int64, restsAt *string, _ string) {
	bin := "no bin"
	if binID != nil {
		bin = fmt.Sprintf("bin %d", *binID)
	}
	at := "no order.delivered"
	if restsAt != nil {
		at = fmt.Sprintf("at %q", *restsAt)
	}
	e.fired = append(e.fired, "delivered "+bin+" "+at)
}

func (e *deliveryLog) EmitOrderCompleted(int64, string, protocol.OrderType, *int64, *int64, string) {
	e.fired = append(e.fired, "completed")
}

// TestDelivery_TheFollowOnsRunOnceAcrossARestart: a delivery is two messages,
// order.delivered (the facts of the bin) and Core's delivered (the status).
// Whichever lands second runs the follow-ons, the delivered event with the
// facts and an auto-confirmed order's confirm, once, with a stop and a start
// of the station between them as without. A repeat of the facts runs nothing;
// an order Core confirms with no delivered (a dug one) runs them at that
// confirm, which is Core's own; an order that ended before its facts runs
// none. Facts for a row that was delivered before the station had their column
// run them.
//
// Scar: the first of the two was once kept in memory, so a restart between
// them dropped both follow-ons.
func TestDelivery_TheFollowOnsRunOnceAcrossARestart(t *testing.T) {
	t.Parallel()
	const seat, uuid = "SYN-SEAT", "uuid-delivery"
	told := `delivered bin 7 at "SYN-SEAT"`
	for _, tc := range []struct {
		name        string
		autoConfirm bool
		steps       []string
		fired       []string
		status      protocol.Status
		receipts    int
	}{
		{name: "the facts, a restart, then delivered", autoConfirm: true,
			steps: []string{"in_transit", "facts", "restart", "delivered"},
			fired: []string{told, "completed"}, status: StatusConfirmed, receipts: 1},
		{name: "delivered, a restart, then the facts", autoConfirm: true,
			steps: []string{"in_transit", "delivered", "restart", "facts"},
			fired: []string{told, "completed"}, status: StatusConfirmed, receipts: 1},
		{name: "the facts twice, before delivered",
			steps: []string{"in_transit", "facts", "restart", "facts", "delivered"},
			fired: []string{told}, status: StatusDelivered},
		{name: "the facts again after both, then Core's confirm",
			steps: []string{"in_transit", "delivered", "facts", "restart", "facts", "confirmed"},
			fired: []string{told, "completed"}, status: StatusConfirmed},
		{name: "facts that name no bin", autoConfirm: true,
			steps: []string{"in_transit", "no bin", "restart", "delivered"},
			fired: []string{`delivered no bin at ""`, "completed"}, status: StatusConfirmed, receipts: 1},
		{name: "a dug order: the facts, a restart, then Core's confirm", autoConfirm: true,
			steps: []string{"reshuffling", "facts", "restart", "confirmed", "confirmed"},
			fired: []string{told, "completed"}, status: StatusConfirmed},
		{name: "a dug order that ended before its facts", autoConfirm: true,
			steps: []string{"reshuffling", "confirmed", "restart", "facts"},
			fired: []string{"completed"}, status: StatusConfirmed},
		{name: "an order a person confirmed before its facts",
			steps: []string{"in_transit", "delivered", "the person's confirm", "restart", "facts"},
			fired: []string{"completed"}, status: StatusConfirmed, receipts: 1},
		{name: "a cancelled order's facts", autoConfirm: true,
			steps: []string{"in_transit", "facts", "restart", "cancelled"},
			fired: []string{"completed"}, status: StatusCancelled},
		{name: "a row delivered before the station had the column", autoConfirm: true,
			steps: []string{"in_transit", "delivered", "the release before", "facts"},
			fired: []string{told, "completed"}, status: StatusConfirmed, receipts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "edge.db")
			log := &deliveryLog{}
			var db *store.DB
			var mgr *Manager
			start := func() {
				var err error
				db, err = store.Open(path)
				testutil.MustNoErr(t, err, "start")
				mgr = NewManager(db, log, "edge")
			}
			start()
			defer func() { db.Close() }()
			id, err := db.CreateOrder(uuid, TypeRetrieve, nil, false, 1, seat, "", "", protocol.Height{}, tc.autoConfirm, "", "", "")
			testutil.MustNoErr(t, err, "create the order")
			version, bin := int64(1), int64(7)
			for _, step := range tc.steps {
				switch step {
				case "restart":
					testutil.MustNoErr(t, db.Close(), "stop")
					start()
				case "the release before":
					var newest int
					testutil.MustNoErr(t, db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&newest), "the newest version")
					testutil.MustNoErr(t, db.Close(), "stop")
					for v := newest; v >= 83; v-- {
						testutil.MustNoErr(t, store.MigrateDown(path, v), "the release before's schema")
					}
					start()
				case "facts":
					testutil.MustNoErr(t, mgr.HandleDeliveredNotice(&protocol.OrderDelivered{OrderUUID: uuid, BinID: &bin,
						BinDestNode: seat, DeliveredAt: time.Now()}), "order.delivered")
				case "no bin":
					testutil.MustNoErr(t, mgr.HandleDeliveredNotice(&protocol.OrderDelivered{OrderUUID: uuid,
						DeliveredAt: time.Now()}), "order.delivered naming no bin")
				case "the person's confirm":
					testutil.MustNoErr(t, mgr.ConfirmDelivery(id, 1), "the person's confirm")
				default:
					version++
					testutil.MustNoErr(t, mgr.ApplyCoreUpdate(&protocol.OrderUpdate{OrderUUID: uuid, Status: step, Version: version}),
						"Core's "+step)
				}
			}
			if !slices.Equal(log.fired, tc.fired) {
				t.Errorf("fired %q, want %q", log.fired, tc.fired)
			}
			row, err := db.GetOrder(id)
			testutil.MustNoErr(t, err, "read the order")
			if row.Status != tc.status {
				t.Errorf("the order reads %s, want %s", row.Status, tc.status)
			}
			if facts := slices.Contains(tc.steps, "facts"); facts && (row.BinID == nil || *row.BinID != bin) {
				t.Errorf("the order's bin is %v, want %d", row.BinID, bin)
			}
			msgs, err := db.ListPendingOutbox(100)
			testutil.MustNoErr(t, err, "read the outbox")
			receipts := 0
			for _, m := range msgs {
				if m.MsgType == protocol.TypeOrderReceipt {
					receipts++
				}
			}
			if receipts != tc.receipts {
				t.Errorf("%d receipts went to Core, want %d", receipts, tc.receipts)
			}
		})
	}
}
