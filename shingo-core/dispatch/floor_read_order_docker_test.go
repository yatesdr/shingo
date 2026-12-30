//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch/plan"
	"shingocore/store/orders"
)

// TestFloorReads_ABinLandingBetweenTheTwoReadsIsSeen: a robot sets its bin down
// while Core reads the floor, between what is coming to a node and what stands
// there. Read in that order the bin is seen as one or the other. order_bins,
// which only the read of what is coming takes, is held until that read waits,
// and the bin lands before it goes on: read second, it finds nothing coming, and
// nothing stood there before.
func TestFloorReads_ABinLandingBetweenTheTwoReadsIsSeen(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, node string
		// at is which of the reads that take order_bins the bin lands at.
		at   int
		sees func(d *Dispatcher, asker *orders.Order) (bool, error)
	}{
		{"the line of a swap", "LINE", 1, func(d *Dispatcher, asker *orders.Order) (bool, error) {
			bare, err := d.lineBare(asker, nil)
			return !bare, err
		}},
		{"the kept spot the station asks Core to see to", "SPOT", 1, func(d *Dispatcher, asker *orders.Order) (bool, error) {
			spot, err := d.db.GetNodeByDotName("SPOT")
			if err != nil {
				return false, err
			}
			f, _, err := d.spotFacts(spot, protocol.SpareKeepRequest{Spot: "SPOT", Line: "LINE", PayloadCode: "PART", Fill: true}, nil)
			return f.Bin != nil || len(f.Orders) > 0, err
		}},
		{"the kept spot a swap fetches from", "SPOT", 1, func(d *Dispatcher, asker *orders.Order) (bool, error) {
			sent := prResolved(prPick("IN"), prDrop("LINE"))
			sent[0].SpareNode = "SPOT"
			spare, err := d.spareAt(asker, sent, "SPOT", false)
			return spare != plan.SpareNone, err
		}},
		{"the kept spot a tool change's leg clears", "SPOT", 3, func(d *Dispatcher, asker *orders.Order) (bool, error) {
			sent := prResolved(prPick("SPOT"), prDrop("IN"))
			sent[0].Takes = protocol.TakesClear
			f := plan.Floor{Spares: map[string]plan.Spare{}, InTheWay: map[string]plan.InTheWay{}}
			err := d.inTheWay(asker, sent, 0, &f)
			return len(f.Spares)+len(f.InTheWay) > 0, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newFitRig(t)
			for _, name := range []string{"LINE", "SPOT", "IN"} {
				prNode(t, r.db, name)
			}
			r.onItsWay("", tc.node, "PART")
			asker := prLegRow(t, r.db, "asker", "", "LINE", "LINE", "IN", "PART", prResolved(prPick("IN"), prDrop("LINE")))

			hold, err := r.db.Begin()
			testutil.MustNoErr(t, err, "open the landing")
			defer hold.Rollback() //nolint:errcheck // committed below
			_, err = hold.Exec(`LOCK TABLE order_bins IN ACCESS EXCLUSIVE MODE`)
			testutil.MustNoErr(t, err, "hold order_bins")
			var saw bool
			read := make(chan error, 1)
			go func() {
				var err error
				saw, err = tc.sees(r.d, asker)
				read <- err
			}()
			testutil.MustNoErr(t, lockWaiters(r.db, 1), "the read of what is coming waits")
			for range tc.at - 1 {
				next, err := r.db.Begin()
				testutil.MustNoErr(t, err, "open the landing behind the first read")
				defer next.Rollback() //nolint:errcheck // committed below
				queued := make(chan error, 1)
				go func() {
					_, err := next.Exec(`LOCK TABLE order_bins IN ACCESS EXCLUSIVE MODE`)
					queued <- err
				}()
				testutil.MustNoErr(t, lockWaiters(r.db, 2), "the landing waits behind the first read")
				testutil.MustNoErr(t, hold.Commit(), "let the first read go")
				testutil.MustNoErr(t, <-queued, "hold order_bins again")
				testutil.MustNoErr(t, lockWaiters(r.db, 1), "the second read waits")
				hold = next
			}
			r.land(hold, "refill")
			testutil.MustNoErr(t, hold.Commit(), "the bin lands")
			testutil.MustNoErr(t, <-read, "read the floor")
			if !saw {
				t.Errorf("a bin landed on %s while Core read it, and Core saw none there and none coming: read what is coming before what stands", tc.node)
			}
		})
	}
}

// TestFitToFloor_ALegDoesNotWaitForItsPartnersBin: the partner's robot brings
// its bin to the kept spot the other leg fetches from. That leg is not held for
// it and goes to the source, by either link: its own, or, that one never
// written, its partner's to it.
func TestFitToFloor_ALegDoesNotWaitForItsPartnersBin(t *testing.T) {
	t.Parallel()
	r := newFitRig(t)
	for prefix, own := range map[string]string{"BOTH-": "BOTH-refill", "ONE-": ""} {
		for _, name := range []string{"LINE", "SPOT", "IN"} {
			prNode(t, r.db, prefix+name)
		}
		r.standAt(prefix+"IN", "PART")
		r.onItsWay(prefix, prefix+"SPOT", "PART")
		_, err := r.db.Exec(`UPDATE orders SET sibling_order_uuid=$1 WHERE edge_uuid=$2`, prefix+"leg", prefix+"refill")
		testutil.MustNoErr(t, err, "the partner names the leg")
		steps := prResolved(prPick(prefix+"IN"), prDrop(prefix+"LINE"))
		steps[0].SpareNode = prefix + "SPOT"
		prLegRow(t, r.db, prefix+"leg", own, prefix+"LINE", prefix+"LINE", prefix+"IN", "PART", steps)
		prScanPass(t, r.d, r.db, prefix+"leg")
		if o := prReloadUUID(t, r.db, prefix+"leg"); o.VendorOrderID == "" {
			t.Errorf("its own link %q: the leg is %s (%s), want its robot sent", own, o.Status, o.QueueReason)
		}
	}
}
