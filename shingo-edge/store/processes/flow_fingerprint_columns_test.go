package processes

import (
	"strings"
	"testing"

	"shingoedge/domain"
)

// splitColumns reads a SQL column list into its names.
func splitColumns(list string) []string {
	var out []string
	for _, col := range strings.Split(list, ",") {
		if col = strings.TrimSpace(col); col != "" {
			out = append(out, col)
		}
	}
	return out
}

// cloneOnlyExclusions are columns the fingerprint reads that the clone list
// leaves out: a stored column of a live claim, so a preview must see it
// change, that a clone must not carry to a new style. There are none.
var cloneOnlyExclusions = map[string]string{}

// fingerprintExclusions are the mirror: columns a clone carries that the
// fingerprint does not read. The fingerprint asks "would this plan still be
// the same plan", so a column no planner reads does not invalidate a preview:
//
//	key_task            no runtime reads it (orders Manager.lookupRouting reads
//	                    the key route alone); the column and Core's field stay,
//	                    and a clone carries it.
//	pack_tolerance_pct  what a station's RELEASE books (a short strict bin
//	                    declared full), not a tick or a plan.
//	hold_limit          how much a strict seat sets aside off the cart: a
//	                    tick's hold, not a plan.
var fingerprintExclusions = map[string]string{
	"key_task":           "no runtime reader on this tree; hashing it invalidated previews for a column that drives nothing",
	"pack_tolerance_pct": "changes a release's booking, not a tick or a plan; hashing it would invalidate previews for a booking setting",
	"hold_limit":         "changes how much a strict seat sets aside off the cart, not a plan; hashing it would invalidate previews for a hold setting",
}

// TestFlowFingerprintColumnsAreCloneClaimColumnsPlusID holds the two lists
// together: domain.FlowFingerprint serialises a claim on the columns
// cloneClaimColumns names, less fingerprintExclusions, plus id and
// cloneOnlyExclusions.
// A column added to the INSERT and to the clone list without reaching the
// fingerprint would be one a preview could not see change; one added to the
// fingerprint and named nowhere here would be a column the fingerprint reads
// that nothing accounts for. The two lists answer different questions (what is
// a claim, what does a copy carry), so the exclusions are named with a reason
// rather than the lists held equal.
func TestFlowFingerprintColumnsAreCloneClaimColumnsPlusID(t *testing.T) {
	t.Parallel()
	clone := splitColumns(cloneClaimColumns)
	got := domain.FlowFingerprintColumns()

	inFingerprint := map[string]bool{}
	for _, c := range got {
		inFingerprint[c] = true
	}
	// (a) EVERY CLONE COLUMN IS IN THE FINGERPRINT. One that is not is a
	// column a preview cannot see change.
	for _, c := range clone {
		if inFingerprint[c] {
			continue
		}
		if _, named := fingerprintExclusions[c]; !named {
			t.Errorf("cloneClaimColumns names %q and the fingerprint does not read it — "+
				"a save that changed it would not be seen as stale. Add it to the fingerprint, "+
				"or say in fingerprintExclusions why no preview needs to see it move", c)
		}
	}
	// An exclusion that has stopped being one is a stale note.
	for c, why := range fingerprintExclusions {
		if inFingerprint[c] {
			t.Errorf("%q is named a fingerprint exclusion (%s) and the fingerprint reads it; drop the note", c, why)
		}
	}
	// (b) EVERY FINGERPRINT COLUMN IS ACCOUNTED FOR: id, a clone column, or a
	// named exclusion.
	inClone := map[string]bool{}
	for _, c := range clone {
		inClone[c] = true
	}
	for _, c := range got {
		if c == "id" || inClone[c] {
			continue
		}
		if _, named := cloneOnlyExclusions[c]; !named {
			t.Errorf("the fingerprint reads %q, which is neither a clone column nor a named "+
				"exclusion — add it to cloneClaimColumns or say here why a clone must not carry it", c)
		}
	}
	// And an exclusion that has stopped being one is a stale note.
	for c := range cloneOnlyExclusions {
		if inClone[c] {
			t.Errorf("%q is named a clone-only exclusion and is in cloneClaimColumns; drop the note", c)
		}
		if !inFingerprint[c] {
			t.Errorf("%q is named a clone-only exclusion and the fingerprint does not read it either; "+
				"it is simply gone, so drop the note", c)
		}
	}
	// (c) THE SHARED COLUMNS KEEP THEIR ORDER. fingerprintClaim writes values
	// in this order and the hash is that string, so a reorder changes every
	// fingerprint on the plant at once.
	var shared, cloneShared []string
	for _, c := range got {
		if inClone[c] {
			shared = append(shared, c)
		}
	}
	for _, c := range clone {
		if _, skipped := fingerprintExclusions[c]; !skipped {
			cloneShared = append(cloneShared, c)
		}
	}
	if len(shared) != len(cloneShared) {
		t.Fatalf("shared columns = %d, clone columns (excluding named exclusions) = %d", len(shared), len(cloneShared))
	}
	for i := range shared {
		if shared[i] != cloneShared[i] {
			t.Errorf("shared column %d is %q in the fingerprint and %q in the clone list — "+
				"the order is the hash", i, shared[i], cloneShared[i])
		}
	}
	if len(got) == 0 || got[0] != "id" {
		t.Errorf("the fingerprint's first column is %v, want id", got[:1])
	}
}
