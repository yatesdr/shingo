package binresolver

import (
	"errors"
	"testing"
	"time"

	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/reservations"
)

// A LANE named as a retrieve source resolves inside that lane, through the
// group scan's ranking, buried check and dig lock
// (GroupResolver.ResolveRetrieveInLane).

// countingStore counts every Store read the resolver makes, so the cost of a
// path is a pinned number rather than a claim in a comment.
type countingStore struct {
	*fakeStore
	reads int
}

func (c *countingStore) ListChildNodes(id int64) ([]*nodes.Node, error) {
	c.reads++
	return c.fakeStore.ListChildNodes(id)
}

func (c *countingStore) ListChildNodesUnlocked(id int64, a reservations.DigAsker) ([]*nodes.Node, error) {
	c.reads++
	return c.fakeStore.ListChildNodesUnlocked(id, a)
}

func (c *countingStore) GetNode(id int64) (*nodes.Node, error) {
	c.reads++
	return c.fakeStore.GetNode(id)
}

func (c *countingStore) GetNodeProperty(id int64, key string) string {
	c.reads++
	return c.fakeStore.GetNodeProperty(id, key)
}

func (c *countingStore) FindSourceBinInLane(id int64, p string, owner int64) (*bins.Bin, error) {
	c.reads++
	return c.fakeStore.FindSourceBinInLane(id, p, owner)
}

func (c *countingStore) FindOldestBuriedBin(id int64, p string) (*bins.Bin, *nodes.Node, error) {
	c.reads++
	return c.fakeStore.FindOldestBuriedBin(id, p)
}

// laneFixture is NGRP 1 with one lane 10, whose mouth slot 11 holds mouth and
// whose slot 12 holds buried (either may be nil).
func laneFixture(mouth, buried *bins.Bin) (*countingStore, *nodes.Node, *nodes.Node) {
	f := newFakeStore()
	grp := ngrpNode(1, "FG-SM")
	lane := laneChild(10, "FG-SM-L1")
	lane.ParentID = &grp.ID
	mouthSlot := &nodes.Node{ID: 11, Name: "FG-SM-L1-S1", Enabled: true, ParentID: &lane.ID}
	deepSlot := &nodes.Node{ID: 12, Name: "FG-SM-L1-S2", Enabled: true, ParentID: &lane.ID}
	for _, n := range []*nodes.Node{grp, lane, mouthSlot, deepSlot} {
		f.nodes[n.ID] = n
	}
	f.children[grp.ID] = []*nodes.Node{lane}
	f.children[lane.ID] = []*nodes.Node{mouthSlot, deepSlot}
	if mouth != nil {
		attachSlot(mouth, mouthSlot)
		f.sourceInLane[lane.ID] = mouth
	}
	if buried != nil {
		// One cart behind the mouth is both the oldest buried and the
		// shallowest buried, so the store answers it to FindOldestBuriedBin
		// (FIFO's read) and FindBuriedBin (COST's) alike.
		attachSlot(buried, deepSlot)
		f.oldestBuried[lane.ID] = laneBuried{bin: buried, slot: deepSlot}
		f.buriedAny[lane.ID] = laneBuried{bin: buried, slot: deepSlot}
	}
	return &countingStore{fakeStore: f}, grp, lane
}

// addEmptyLane gives laneFixture's group a second lane with nothing in it, so
// the group is not one lane and runs the rule it stores, FIFO by default.
func addEmptyLane(c *countingStore, grp *nodes.Node) {
	empty := laneChild(20, "FG-SM-L2")
	empty.ParentID = &grp.ID
	c.nodes[empty.ID] = empty
	c.children[grp.ID] = append(c.children[grp.ID], empty)
}

func laneBin(id int64, uop int, age time.Duration) *bins.Bin {
	at := time.Now().Add(-age)
	return &bins.Bin{ID: id, Status: "available", ManifestConfirmed: true, PayloadCode: "PART-A",
		UOPRemaining: uop, UOPCapacity: 100, LoadedAt: &at}
}

func fullOnly(b *bins.Bin) bool { return b.UOPRemaining >= b.UOPCapacity }

func TestResolveRetrieveInLane_TakesTheMouth(t *testing.T) {
	t.Parallel()
	c, _, lane := laneFixture(laneBin(501, 100, time.Hour), nil)
	res, err := (&DefaultResolver{DB: c}).Resolve(lane, ResolveModeRetrieve, "PART-A", NoBinType, reservations.Anyone, nil)
	if err != nil || res == nil || res.Bin == nil || res.Bin.ID != 501 || res.Node == nil || res.Node.ID != 11 {
		t.Fatalf("res=%v err=%v, want the mouth bin 501 at slot 11", res, err)
	}
}

// TestResolveRetrieveInLane_DigsForAFullBehindAPartial: a partial at the
// mouth, an older full behind it, and a caller that can use only fulls; the
// full is dug for, instead of the need waiting on the mouth. The group is one
// lane, so it runs COST's rule, which digs only because the filter refuses the
// mouth; FIFO's comparison has its own pins, the two tests below.
func TestResolveRetrieveInLane_DigsForAFullBehindAPartial(t *testing.T) {
	t.Parallel()
	c, _, lane := laneFixture(laneBin(501, 40, time.Hour), laneBin(502, 100, 2*time.Hour))
	_, err := (&DefaultResolver{DB: c}).Resolve(lane, ResolveModeRetrieve, "PART-A", NoBinType, reservations.Anyone, fullOnly)
	var bErr *BuriedError
	if !errors.As(err, &bErr) || bErr.Bin == nil || bErr.Bin.ID != 502 || bErr.LaneID != 10 {
		t.Fatalf("err=%v, want a BuriedError for the full 502 in lane 10", err)
	}
}

// Nothing in the lane: a plain error, never structural — the lane may simply be
// empty now, and the finder queues scoped on it.
func TestResolveRetrieveInLane_EmptyLaneWaits(t *testing.T) {
	t.Parallel()
	c, _, lane := laneFixture(nil, nil)
	_, err := (&DefaultResolver{DB: c}).Resolve(lane, ResolveModeRetrieve, "PART-A", NoBinType, reservations.Anyone, nil)
	var sErr *StructuralError
	if err == nil || errors.As(err, &sErr) {
		t.Fatalf("err=%v, want a plain (non-structural) error", err)
	}
}

// A lane another order is digging is not searched, exactly as the group scan
// drops it from its candidates.
func TestResolveRetrieveInLane_DigHeldLaneIsNotSearched(t *testing.T) {
	t.Parallel()
	c, _, lane := laneFixture(laneBin(501, 100, time.Hour), nil)
	c.lockLaneForDig(lane.ID)
	res, err := (&DefaultResolver{DB: c}).Resolve(lane, ResolveModeRetrieve, "PART-A", NoBinType, reservations.Anyone, nil)
	if err == nil {
		t.Fatalf("res=%v, want the dig-held lane refused", res)
	}
}

// THE READ COUNT. laneFixture's group is one lane, so it runs COST's rule
// (retrieveRule), which reads no buried bin while the mouth holds one. A lane
// source costs five reads: the parent's unlocked children (the dig lock), its
// retrieve_algorithm property and its children (retrieveRule), the mouth bin
// and its slot. Through the group it costs six: DefaultResolver.Resolve also
// lists the group's children. So a LANE source reads no more than the
// node-group path it now matches, and nothing here is an Edge round trip.
func TestResolveRetrieveInLane_ReadsNoMoreThanTheGroupPath(t *testing.T) {
	t.Parallel()
	c, grp, lane := laneFixture(laneBin(501, 100, time.Hour), nil)
	r := &DefaultResolver{DB: c}

	if _, err := r.Resolve(lane, ResolveModeRetrieve, "PART-A", NoBinType, reservations.Anyone, nil); err != nil {
		t.Fatalf("lane resolve: %v", err)
	}
	laneReads := c.reads

	c.reads = 0
	if _, err := r.Resolve(grp, ResolveModeRetrieve, "PART-A", NoBinType, reservations.Anyone, nil); err != nil {
		t.Fatalf("group resolve: %v", err)
	}
	groupReads := c.reads

	if laneReads != 5 {
		t.Errorf("LANE source reads = %d, want 5", laneReads)
	}
	if groupReads != 6 {
		t.Errorf("one-lane NGRP reads = %d, want 6", groupReads)
	}
}

// TestResolveRetrieveInLane_AFilteredMouthLosesTheComparison pins BinFilter
// asked at selection: the mouth holds the oldest bin, a partial, and a younger
// full stands behind it, for a caller that can use only fulls. Refused at
// selection, the partial is not the answer and the full is dug for; vetoed
// after the answer, the partial would win on age on every pass.
//
// Scar: a drain window once let the resolver pick its favourite and vetoed it
// afterwards. The scan named the same FIFO-oldest partial 1,715 times, the
// veto refused it 1,715 times, and three full carriers at clear lane mouths
// were never considered.
//
// The group has a second, empty lane (addEmptyLane), so it runs FIFO and the
// comparison is FIFO's.
func TestResolveRetrieveInLane_AFilteredMouthLosesTheComparison(t *testing.T) {
	t.Parallel()
	c, grp, lane := laneFixture(laneBin(501, 40, 2*time.Hour), laneBin(502, 100, time.Hour))
	addEmptyLane(c, grp)
	res, err := (&DefaultResolver{DB: c}).Resolve(lane, ResolveModeRetrieve, "PART-A", NoBinType, reservations.Anyone, fullOnly)
	var bErr *BuriedError
	if !errors.As(err, &bErr) || bErr.Bin == nil || bErr.Bin.ID != 502 {
		t.Fatalf("res=%v err=%v, want a BuriedError for the full 502, not the refused partial 501", res, err)
	}
}

// TestResolveRetrieveInLane_NoDigForABuriedBinTheCallerRefuses pins the filter
// in the buried lookup: the oldest bin, a partial, is buried behind a younger
// full at the mouth, for a caller that can use only fulls. The mouth's full is
// the answer: a dig is not spent exposing a carrier the caller refuses on
// arrival. The group has a second, empty lane (addEmptyLane), so it runs FIFO,
// the rule that asks the buried lookup with a cart at the mouth.
func TestResolveRetrieveInLane_NoDigForABuriedBinTheCallerRefuses(t *testing.T) {
	t.Parallel()
	c, grp, lane := laneFixture(laneBin(501, 100, time.Hour), laneBin(502, 40, 2*time.Hour))
	addEmptyLane(c, grp)
	res, err := (&DefaultResolver{DB: c}).Resolve(lane, ResolveModeRetrieve, "PART-A", NoBinType, reservations.Anyone, fullOnly)
	if err != nil || res == nil || res.Bin == nil || res.Bin.ID != 501 {
		t.Fatalf("res=%v err=%v, want the mouth's full 501 (no dig for the refused partial 502)", res, err)
	}
}
