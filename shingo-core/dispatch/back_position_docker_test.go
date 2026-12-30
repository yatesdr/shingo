//go:build docker

package dispatch

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/fitvectors"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// back_position_docker_test.go: an index pair as the Edge sends it, on a floor
// whose back holds no bin. The lift there names where to fetch from (ElseFrom).
// TestFitToFloor_TheFloorIsReadFromCoresRows drives the floors whose back holds
// the right bin; TestFedPosition_AWrongBinGoesHomeAndThePairGoes (engine) the
// wrong one.

// backFloor lays c with its source a group of slots, stock of which hold the bin
// c brings, and sends c's pair. It returns the legs and the slots.
func (r fitRig) backFloor(prefix string, c fitvectors.Case, stock int) (legs []*orders.Order, slots []*nodes.Node) {
	r.t.Helper()
	grp, err := r.db.CreateNodeGroup(prefix + "GRP")
	testutil.MustNoErr(r.t, err, "the source")
	testdb.MarkGroup(r.t, r.db, grp)
	for i := range 2 {
		s := &nodes.Node{Name: fmt.Sprintf("%sGRP-%d", prefix, i+1), Enabled: true, ParentID: &grp}
		testutil.MustNoErr(r.t, r.db.CreateNode(s), "a slot")
		slots = append(slots, s)
		if i < stock {
			r.stand(s, broughtBy(c))
		}
	}
	r.lay(prefix, c)
	for i := range c.Sent {
		c.Sent[i].Steps = []byte(strings.ReplaceAll(string(c.Sent[i].Steps), `"IN"`, `"GRP"`))
	}
	return r.send(prefix, c, testEnvelope()), slots
}

// broughtBy is the part c's swap brings, blank for an empty.
func broughtBy(c fitvectors.Case) string {
	switch {
	case c.Role == string(protocol.ClaimRoleProduce):
		return ""
	case c.Moment == "changeover":
		return "NEXT"
	}
	return "PART"
}

// indexCases are the table's index pairs that name no kept spot, their back as
// given.
func indexCases(t *testing.T, back string) []fitvectors.Case {
	t.Helper()
	cases, err := fitvectors.Cases()
	testutil.MustNoErr(t, err, "the table")
	cases = slices.DeleteFunc(cases, func(c fitvectors.Case) bool {
		return !strings.HasPrefix(c.Shape, "index/robot") || c.Floor.Back != back || c.Floor.Spot != "none"
	})
	if len(cases) == 0 {
		t.Fatalf("the table has no index pair whose back is %s", back)
	}
	return cases
}

// TestElseFrom_ABareBackIsFetchedForOnEveryFloor: with the back bare and nothing
// coming to it, every index pair of the table goes, at a steady swap and at a
// changeover, on a full line and a bare one. The lift at the back is at the
// source, the rest of the plan is as it is with a bin there, and no two lifts of
// the pair are of one slot, one robot's own two among them.
// cost: one database, every index pair of the table laid out on it, sent and read back in turn: the slot each
// lift gets is picked in Core's rows, which the fit's own table does not hold.
func TestElseFrom_ABareBackIsFetchedForOnEveryFloor(t *testing.T) {
	t.Parallel()
	r := newFitRig(t)
	for n, c := range indexCases(t, "bare") {
		prefix := fmt.Sprintf("BB%d-", n)
		legs, _ := r.backFloor(prefix, c, 2)
		lifted, fetched := map[string]bool{}, false
		for i, o := range legs {
			if o.Status == protocol.StatusSkipped {
				continue
			}
			if o.VendorOrderID == "" {
				t.Errorf("%s, leg %d did not go: %s, %s (%s)", c.Name, i, o.Status, o.QueueReason, o.QueueCause)
				continue
			}
			for _, s := range storedPlan(t, o) {
				if s.Action != protocol.ActionPickup {
					continue
				}
				if s.Node == prefix+"B" || lifted[s.Node] {
					t.Errorf("%s, leg %d lifts at %s: want each lift at a slot of its own, none at the bare back", c.Name, i, s.Node)
				}
				lifted[s.Node], fetched = true, fetched || s.ElseFrom != "" && strings.HasPrefix(s.Node, prefix+"GRP-")
			}
		}
		if !fetched {
			t.Errorf("%s: no leg fetches the back's bin from the source", c.Name)
		}
	}
}

// TestElseFrom_ABinComingToTheBackIsWaitedFor: with a bin on its way to the bare
// back the pair waits for it, as it was sent, at a changeover as at a steady swap.
// cost: one database, every index pair of the table on it in turn, each with a robot on its way: what is
// coming is read from Core's rows, which the fit's own table does not hold.
func TestElseFrom_ABinComingToTheBackIsWaitedFor(t *testing.T) {
	t.Parallel()
	r := newFitRig(t)
	for n, c := range indexCases(t, "coming") {
		prefix := fmt.Sprintf("BC%d-", n)
		from := prNode(t, r.db, prefix+"AWAY")
		b := r.stand(from, broughtBy(c))
		o := &orders.Order{EdgeUUID: prefix + "coming", StationUID: "line-1", OrderType: OrderTypeRetrieve, Status: StatusInTransit,
			Quantity: 1, SourceNode: from.Name, DeliveryNode: prefix + "B"}
		testutil.MustNoErr(t, r.db.CreateOrder(o), "the bin on its way")
		testdb.ClaimBinForTest(t, r.db, b.ID, o.ID)
		legs, _ := r.backFloor(prefix, c, 2)
		for i, o := range legs {
			if o.Status == protocol.StatusSkipped {
				continue
			}
			if o.VendorOrderID != "" || o.QueueCause != string(CauseHoldingForOutside) {
				t.Errorf("%s, leg %d is %s under %q (vendor %q), want it waiting for the bin on its way", c.Name, i, o.Status, o.QueueCause, o.VendorOrderID)
			}
		}
	}
}

// TestElseFrom_OneBinForTwoLiftsIsWaitedForNotHeld: the source holds one bin and
// the pair needs two. It waits, holding nothing another line could take, and goes
// when the second stands there, whichever robot refills the back.
// cost: one database, every index pair of the table on it in turn, each passed twice: what a waiting pair
// holds is Core's rows, which the fit's own table does not hold.
func TestElseFrom_OneBinForTwoLiftsIsWaitedForNotHeld(t *testing.T) {
	t.Parallel()
	r := newFitRig(t)
	for n, c := range indexCases(t, "bare") {
		if c.Shape == "index/robot 3 refills" {
			continue // the pair fetches one bin
		}
		prefix := fmt.Sprintf("BO%d-", n)
		legs, slots := r.backFloor(prefix, c, 1)
		var uuids []string
		for i, o := range legs {
			if o.Status == protocol.StatusSkipped {
				continue
			}
			uuids = append(uuids, o.EdgeUUID)
			if o.VendorOrderID != "" {
				t.Errorf("%s, leg %d went with one bin for two lifts", c.Name, i)
			}
		}
		held, err := r.db.ListBinsByNode(slots[0].ID)
		testutil.MustNoErr(t, err, "the one bin")
		if len(uuids) == 2 && (held[0].ClaimedBy != nil || held[0].HasPendingReservation) {
			t.Errorf("%s: the waiting pair holds the one bin", c.Name)
		}
		r.stand(slots[1], broughtBy(c))
		for range 3 {
			prScanPass(t, r.d, r.db, uuids...)
		}
		for _, u := range uuids {
			if o := prReloadUUID(t, r.db, u); o.VendorOrderID == "" && o.Status != protocol.StatusSkipped {
				t.Errorf("%s: with two bins there %s did not go: %s, %s (%s)", c.Name, u, o.Status, o.QueueReason, o.QueueCause)
			}
		}
	}
}
