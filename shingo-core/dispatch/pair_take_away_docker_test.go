//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/store/orders"
)

// TestPair_TheTakeAwayIsSkippedOnlyWhenItsPartnerGoes: a two-robot swap sent on
// a bare line with no stock. The robot that takes the old bin away has nothing
// to lift, and waits with its partner instead of being skipped: a person may
// feed the line meanwhile, or another order's bin land there. It is skipped when
// the partner's robot is sent, and not when the fleet refuses that robot. In
// both orders the legs are made in.
func TestPair_TheTakeAwayIsSkippedOnlyWhenItsPartnerGoes(t *testing.T) {
	t.Parallel()
	for _, shape := range []struct {
		name string
		take int // the leg that takes the old bin away
	}{
		{"two_robot, consume, steady, line empty, spot bare", 1},
		{"index/robot 2 refills, consume, steady, line empty, spot none, back right", 0},
	} {
		t.Run(shape.name, func(t *testing.T) {
			t.Parallel()
			r, c := newFitRig(t), fitCase(t, shape.name)
			// dry lays the case with nothing at the source, a bin on its way to
			// the line if coming, and sends it.
			dry := func(prefix string, coming bool) (take, fill *orders.Order) {
				r.lay(prefix, c)
				r.clear(prefix + "IN")
				if coming {
					r.clear(prefix + "OUT")
					r.onItsWay(prefix, prefix+"LINE", "PART")
				}
				legs := r.send(prefix, c, testEnvelope())
				take, fill = legs[shape.take], legs[1-shape.take]
				for _, o := range legs {
					if o.Status != StatusQueued || o.QueueCode != string(protocol.QueueWaitingForMaterial) || o.QueueReason != fill.QueueReason {
						t.Errorf("no stock: %s is %s (%s), want it queued for material as its partner is", o.EdgeUUID, o.Status, o.QueueReason)
					}
				}
				return take, fill
			}
			pass := func(prefix string, legs ...*orders.Order) {
				prScanPass(t, r.d, r.db, prefix+"leg-1", prefix+"leg-0")
				for _, o := range legs {
					*o = *prReload(t, r.db, o.ID)
				}
			}

			t.Run("the line stays bare", func(t *testing.T) {
				take, fill := dry("BARE-", false)
				r.standAt("BARE-IN", "PART")
				pass("BARE-", take, fill)
				if fill.VendorOrderID == "" || take.Status != StatusSkipped {
					t.Errorf("stock came: the refill is %s (%s) and the take-away %s, want one sent and the other skipped", fill.Status, fill.QueueReason, take.Status)
				}
			})
			for _, fed := range []struct {
				name, prefix string
				coming       bool
			}{{"a person feeds the line", "FED-", false}, {"another order's bin lands on the line", "LANDS-", true}} {
				t.Run(fed.name, func(t *testing.T) {
					take, fill := dry(fed.prefix, fed.coming)
					r.clear(fed.prefix + "OUT")
					if fed.coming {
						r.land(r.db, fed.prefix+"refill")
					} else {
						r.standAt(fed.prefix+"LINE", "PART")
					}
					r.standAt(fed.prefix+"IN", "PART")
					pass(fed.prefix, take, fill)
					if fill.VendorOrderID == "" || take.VendorOrderID == "" {
						t.Fatalf("stock came: the refill is %s (%s) and the take-away %s (%s), want both sent", fill.Status, fill.QueueReason, take.Status, take.QueueReason)
					}
					line, err := r.db.GetNodeByDotName(fed.prefix + "LINE")
					testutil.MustNoErr(t, err, "the line")
					on, err := r.db.ListBinsByNode(line.ID)
					testutil.MustNoErr(t, err, "the line's bin")
					if len(on) != 1 || on[0].ClaimedBy == nil || *on[0].ClaimedBy != take.ID {
						t.Errorf("the line's bin is not the take-away's, order %d: %+v", take.ID, on)
					}
				})
			}
			t.Run("the fleet refuses the refill", func(t *testing.T) {
				take, fill := dry("REFUSED-", false)
				r.standAt("REFUSED-IN", "PART")
				r.backend.SetFail(true)
				pass("REFUSED-", take, fill)
				for _, o := range []*orders.Order{take, fill} {
					if o.Status != StatusQueued || o.QueueCode != string(protocol.QueueFleetUnavailable) {
						t.Errorf("refused: %s is %s (%s), want both waiting for the fleet", o.EdgeUUID, o.Status, o.QueueReason)
					}
				}
				r.backend.SetFail(false)
				pass("REFUSED-", take, fill)
				if fill.VendorOrderID == "" || take.Status != StatusSkipped {
					t.Errorf("taken: the refill is %s (%s) and the take-away %s, want one sent and the other skipped", fill.Status, fill.QueueReason, take.Status)
				}
			})
		})
	}
}
