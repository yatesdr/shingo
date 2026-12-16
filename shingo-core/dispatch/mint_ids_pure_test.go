package dispatch

import (
	"strings"
	"testing"
)

// mint_ids_pure_test.go — the two id mints, and why one must be unique while the
// other must NOT be.
//
// Every block id this system emits is "<vendorOrderID>-b<n>". So the uniqueness
// of a block id across orders is entirely inherited from the vendor id, and the
// uniqueness of a block id WITHIN an order is entirely mintBlockID's numbering.
// Those are different scopes with opposite requirements, and the pair is easy to
// "tidy" into a bug — which is what these pin.

// TestMintVendorOrderID_CarriesTheOrderID pins that the vendor id carries the order
// id, so two orders cannot produce the same vendor id, and therefore the same block
// id, whatever their block numbering does: uniqueness by construction, which a
// collision test cannot tell from uniqueness by luck.
//
// MUTATION: drop the order id from mintVendorOrderID's format string: "distinct
// orders" still passes (a uuid fragment is very probably distinct) and "carries
// the order id" fires.
func TestMintVendorOrderID_CarriesTheOrderID(t *testing.T) {
	t.Parallel()

	got := mintVendorOrderID(4017)
	if !strings.HasPrefix(got, VendorIDPrefix+"4017-") {
		t.Errorf("mintVendorOrderID(4017) = %q, want the prefix %q followed by the order id — the "+
			"order id is what makes two orders' block ids distinct, and a fleet-side id that cannot "+
			"be traced back to an order is also unusable for diagnosis", got, VendorIDPrefix)
	}

	// Distinct orders, distinct ids — the consequence, asserted separately from
	// the derivation above so a mutation can tell them apart.
	a, b := mintVendorOrderID(1), mintVendorOrderID(2)
	if a == b {
		t.Errorf("mintVendorOrderID(1) and (2) both returned %q", a)
	}

	// The same order minted twice differs too. This is NOT the uniqueness
	// argument — it is disambiguation for order-id reuse across a database reset,
	// and it is worth pinning only so the uuid fragment is not "simplified" away
	// on the grounds that the order id alone is unique.
	if x, y := mintVendorOrderID(7), mintVendorOrderID(7); x == y {
		t.Errorf("two mints for order 7 both returned %q; the uuid fragment disambiguates a reused "+
			"order id and must not be dropped", x)
	}
}

// TestMintBlockID_IsDeterministic pins the opposite property: an append of one
// tail cut twice (a refused append retried, ClaimAppend's doc) computes the same
// ids, so Core's block record (orders.block_actions) stays keyed on what the
// fleet holds. Of two appends of one tail at once, Core turns the second away,
// not the ids (the wait's claim, waitClaim, PIN:
// TestAppendSegment_ASecondAppendAtOneWaitIsTurnedAway); the fleet refusing a
// repeated id is the backstop under it (the simulator's, PIN:
// TestReleaseOrder_ARepeatedBlockIDIsRefused).
//
// MUTATION: append any entropy to mintBlockID's return: the determinism assertion fires.
func TestMintBlockID_IsDeterministic(t *testing.T) {
	t.Parallel()

	vendor := mintVendorOrderID(42)
	first, second := mintBlockID(vendor, 1), mintBlockID(vendor, 1)
	if first != second {
		t.Fatalf("mintBlockID is not deterministic: %q then %q for the same (vendorOrderID, n).\n"+
			"A tail cut twice must compute the SAME block ids, or Core's block record names blocks "+
			"the fleet was never sent", first, second)
	}

	// Different n, different id — the within-order half of the contract. Without
	// this, "deterministic" would be satisfiable by returning a constant.
	if a, b := mintBlockID(vendor, 1), mintBlockID(vendor, 2); a == b {
		t.Errorf("mintBlockID(v, 1) and (v, 2) both returned %q — blocks within one order must be "+
			"distinguishable", a)
	}

	// And the block id is scoped under its vendor id, which is what carries the
	// cross-order distinction down from mintVendorOrderID.
	if !strings.HasPrefix(first, vendor) {
		t.Errorf("mintBlockID returned %q, which is not scoped under the vendor id %q — cross-order "+
			"distinctness is inherited from the vendor id and nothing else provides it", first, vendor)
	}
}
