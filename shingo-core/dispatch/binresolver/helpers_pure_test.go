package binresolver

import (
	"testing"

	"shingocore/domain"
	"shingocore/store/bins"
	"shingocore/store/nodes"
)

func TestBinUnavailableReason_Available(t *testing.T) {
	t.Parallel()
	b := &bins.Bin{Status: domain.BinStatusAvailable}
	if got := BinUnavailableReason(b, "PART-A", domain.BinTypeRule{}); got != "" {
		t.Errorf("available bin: got %q, want empty", got)
	}
}

// TestBinUnavailableReason_Claimed pins that a claimed bin is refused with a
// reason, which is how an operator learns why a bin at the right node was
// skipped.
//
// Scar: a line bin once stood visibly at its node with a matching payload and
// the claim failed with no log saying why: only a payload mismatch was logged,
// so a claimed_by or status refusal was silent.
func TestBinUnavailableReason_Claimed(t *testing.T) {
	t.Parallel()
	claimedBy := int64(42)
	b := &bins.Bin{Status: domain.BinStatusAvailable, ClaimedBy: &claimedBy}
	got := BinUnavailableReason(b, "PART-A", domain.BinTypeRule{})
	if got == "" {
		t.Error("claimed bin: got empty reason, want rejection")
	}
}

func TestBinUnavailableReason_BadStatus(t *testing.T) {
	t.Parallel()
	for _, status := range []domain.BinStatus{
		domain.BinStatusMaintenance, domain.BinStatusFlagged,
		domain.BinStatusRetired,
	} {
		b := &bins.Bin{Status: status}
		got := BinUnavailableReason(b, "", domain.BinTypeRule{})
		if got == "" {
			t.Errorf("status=%q: got empty reason, want rejection", status)
		}
	}
}

func TestBinUnavailableReason_PayloadMismatch(t *testing.T) {
	t.Parallel()
	b := &bins.Bin{Status: domain.BinStatusAvailable, PayloadCode: "PART-B"}
	got := BinUnavailableReason(b, "PART-A", domain.BinTypeRule{})
	if got == "" {
		t.Error("payload mismatch: got empty reason, want rejection")
	}
}

func TestBinUnavailableReason_EmptyPayloadCode_Passes(t *testing.T) {
	t.Parallel()
	b := &bins.Bin{Status: domain.BinStatusAvailable, PayloadCode: "PART-B"}
	if got := BinUnavailableReason(b, "", domain.BinTypeRule{}); got != "" {
		t.Errorf("empty order payload code should pass: got %q", got)
	}
	binEmpty := &bins.Bin{Status: domain.BinStatusAvailable, PayloadCode: ""}
	if got := BinUnavailableReason(binEmpty, "PART-A", domain.BinTypeRule{}); got != "" {
		t.Errorf("empty bin payload code should pass: got %q", got)
	}
}

func TestBestStorageCandidate_Empty(t *testing.T) {
	t.Parallel()
	if got := bestStorageCandidate(nil); got != nil {
		t.Errorf("got %v, want nil", got)
	}
}

func TestBestStorageCandidate_PrefersMatch(t *testing.T) {
	t.Parallel()
	n1 := &nodes.Node{Name: "SLOT-1"}
	n2 := &nodes.Node{Name: "SLOT-2"}
	candidates := []storageCandidate{
		{node: n1, hasMatch: false, count: 2},
		{node: n2, hasMatch: true, count: 5},
	}
	got := bestStorageCandidate(candidates)
	if got.Name != "SLOT-2" {
		t.Errorf("got %q, want SLOT-2 (has matching payload)", got.Name)
	}
}

func TestBestStorageCandidate_PrefersEmptiest(t *testing.T) {
	t.Parallel()
	n1 := &nodes.Node{Name: "SLOT-1"}
	n2 := &nodes.Node{Name: "SLOT-2"}
	n3 := &nodes.Node{Name: "SLOT-3"}
	candidates := []storageCandidate{
		{node: n1, hasMatch: true, count: 5},
		{node: n2, hasMatch: true, count: 3},
		{node: n3, hasMatch: true, count: 7},
	}
	got := bestStorageCandidate(candidates)
	if got.Name != "SLOT-2" {
		t.Errorf("got %q, want SLOT-2 (fewest bins)", got.Name)
	}
}

func TestBestStorageCandidate_Single(t *testing.T) {
	t.Parallel()
	n1 := &nodes.Node{Name: "SLOT-1"}
	candidates := []storageCandidate{{node: n1, hasMatch: false, count: 0}}
	got := bestStorageCandidate(candidates)
	if got.Name != "SLOT-1" {
		t.Errorf("got %v, want SLOT-1", got)
	}
}

// Resolve-around is an equal-depth tiebreak: depth outranks it, and it outranks
// the emptiest.

func TestBestStorageCandidate_ResolveAround_EqualDepthPrefersCompatible(t *testing.T) {
	t.Parallel()
	blocked := &nodes.Node{Name: "LANE-BLOCKED"}
	free := &nodes.Node{Name: "LANE-FREE"}
	// Same depth, same fill — only mouth compatibility differs. The compatible
	// lane must win so the order does not stall at a mode-held mouth.
	candidates := []storageCandidate{
		{node: blocked, hasMatch: true, depth: 3, count: 1, laneCompatible: false},
		{node: free, hasMatch: true, depth: 3, count: 1, laneCompatible: true},
	}
	if got := bestStorageCandidate(candidates); got.Name != "LANE-FREE" {
		t.Errorf("got %q, want LANE-FREE (compatible mouth wins the equal-depth tie)", got.Name)
	}
}

func TestBestStorageCandidate_ResolveAround_DepthBeatsCompatible(t *testing.T) {
	t.Parallel()
	deepBlocked := &nodes.Node{Name: "LANE-DEEP-BLOCKED"}
	shallowFree := &nodes.Node{Name: "LANE-SHALLOW-FREE"}
	// The deeper lane is mouth-blocked, the shallower lane is compatible. Depth is
	// ALWAYS respected: the deeper lane must still win — resolve-around never
	// demotes a deeper slot (the order waits at the mouth instead).
	candidates := []storageCandidate{
		{node: shallowFree, hasMatch: true, depth: 1, count: 0, laneCompatible: true},
		{node: deepBlocked, hasMatch: true, depth: 3, count: 5, laneCompatible: false},
	}
	if got := bestStorageCandidate(candidates); got.Name != "LANE-DEEP-BLOCKED" {
		t.Errorf("got %q, want LANE-DEEP-BLOCKED (depth outranks compatibility)", got.Name)
	}
}

func TestBestStorageCandidate_ResolveAround_CompatBeatsEmptiest(t *testing.T) {
	t.Parallel()
	fullCompat := &nodes.Node{Name: "LANE-COMPAT"}
	emptyBlocked := &nodes.Node{Name: "LANE-BLOCKED"}
	// Equal depth: compatibility sits ABOVE the emptiest-lane tiebreak, so the
	// compatible-but-fuller lane beats the emptier-but-blocked one.
	candidates := []storageCandidate{
		{node: emptyBlocked, hasMatch: true, depth: 2, count: 0, laneCompatible: false},
		{node: fullCompat, hasMatch: true, depth: 2, count: 4, laneCompatible: true},
	}
	if got := bestStorageCandidate(candidates); got.Name != "LANE-COMPAT" {
		t.Errorf("got %q, want LANE-COMPAT (compatibility outranks emptiest)", got.Name)
	}
}

func TestBestStorageCandidate_ResolveAround_OffIsByteIdentical(t *testing.T) {
	t.Parallel()
	// With the arm off, every candidate's laneCompatible is false, so ranking
	// falls through to depth, then count.
	deep := &nodes.Node{Name: "LANE-DEEP"}
	shallowEmpty := &nodes.Node{Name: "LANE-SHALLOW-EMPTY"}
	candidates := []storageCandidate{
		{node: shallowEmpty, hasMatch: true, depth: 1, count: 0, laneCompatible: false},
		{node: deep, hasMatch: true, depth: 3, count: 9, laneCompatible: false},
	}
	if got := bestStorageCandidate(candidates); got.Name != "LANE-DEEP" {
		t.Errorf("got %q, want LANE-DEEP (arm off → depth packing unchanged)", got.Name)
	}
}

// retrievable is a bin the group scan's slot-child predicate takes for PART-A
// under the zero carrier rule, so each pin below moves one field off it.
func retrievable() *bins.Bin {
	return &bins.Bin{ID: 1, Status: domain.BinStatusAvailable, PayloadCode: "PART-A",
		ManifestConfirmed: true, UOPRemaining: 5, UOPCapacity: 10}
}

// TestIsBinAvailableForRetrieve_RefusesALockedBin pins that the group scan
// refuses a locked bin at selection, not only at the claim.
//
// Scar: a locked bin once passed selection, took a soft reservation (Acquire
// asks no lock) and failed the hard claim's locked=false CAS. The order
// requeued as claim-failed, and the reservation, never released, hid the bin
// from every reader that excludes pending holds until the order ended.
func TestIsBinAvailableForRetrieve_RefusesALockedBin(t *testing.T) {
	t.Parallel()
	if !isBinAvailableForRetrieve(retrievable(), "PART-A", domain.BinTypeRule{}, domain.Anyone) {
		t.Fatal("the unlocked fixture bin is refused: the fixture no longer isolates the lock")
	}
	b := retrievable()
	b.Locked = true
	if isBinAvailableForRetrieve(b, "PART-A", domain.BinTypeRule{}, domain.Anyone) {
		t.Error("a locked bin is a retrieve candidate")
	}
}

// TestIsBinAvailableForRetrieve_AStrangersHoldRefusesItsHolderDoesNot pins the
// owner-aware reservation arm: a pending reservation refuses every asker but
// the order holding it, and domain.Anyone holds none.
//
// Scar: owner-blind, the arm refused an order the bin it had itself reserved
// on every re-resolve; left out, it handed back a bin another order had
// planned for, the reserve conflicted, and the order parked as though it had
// lost a race while a free bin stood beside it.
func TestIsBinAvailableForRetrieve_AStrangersHoldRefusesItsHolderDoesNot(t *testing.T) {
	t.Parallel()
	holder := int64(7)
	b := retrievable()
	b.HasPendingReservation, b.PendingReservedBy = true, &holder
	for _, c := range []struct {
		name  string
		asker domain.DigAsker
		want  bool
	}{
		{"its holder", domain.DigAsker{OrderID: holder, LaneOwner: holder}, true},
		{"another order", domain.DigAsker{OrderID: 8, LaneOwner: 8}, false},
		{"nobody in particular", domain.Anyone, false},
	} {
		if got := isBinAvailableForRetrieve(b, "PART-A", domain.BinTypeRule{}, c.asker); got != c.want {
			t.Errorf("%s: available = %v, want %v", c.name, got, c.want)
		}
	}
}
