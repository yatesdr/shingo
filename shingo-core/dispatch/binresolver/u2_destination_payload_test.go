package binresolver

import (
	"testing"

	"shingocore/store/reservations"
)

// TestU2Destination_StalePartIsGatedByTheDestinationRule: an empty-out (U2)
// that names the part it just cleared carries it into destination resolution
// (plan.StoreDestination with order.PayloadCode), where payloadAllowedAt gates
// every child on it. So a destination whose slots declare what they hold
// refuses the U2 on the stale part and accepts the payload-less U2. The
// fixture is flatPayloadStore: one flat slot declaring CLIP; STUD stands for
// the part the unloader just cleared.
func TestU2Destination_StalePartIsGatedByTheDestinationRule(t *testing.T) {
	t.Parallel()
	f, grp := flatPayloadStore("")
	r := &GroupResolver{DB: f}

	if _, err := r.ResolveStore(grp, "STUD", UnknownBinType("test: U2 names no carrier"), reservations.Anyone); err == nil {
		t.Fatal("a U2 tagged with the cleared part STUD was accepted at a slot declared for CLIP; " +
			"at c0c525c0 payloadAllowedAt refuses it")
	}
	if _, err := r.ResolveStore(grp, "", UnknownBinType("test: U2 names no carrier"), reservations.Anyone); err != nil {
		t.Fatalf("the payload-less U2 was refused at the same destination: %v", err)
	}
}
