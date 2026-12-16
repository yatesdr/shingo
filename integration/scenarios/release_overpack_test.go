// A cart the line draws below 0, in both books (the strokes reach Core on the
// station's log): it is released at the count the Edge's seat reads,
// negative, and Core writes 0 with its ledger row
// carrying the declared count (the bins page's timeline: "released at 0
// (overpack N)").
//
//go:build docker

package scenarios

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"

	"shingocore/service"
	coreharness "shingocore/testharness"
)

// TestScenario_H_R6_ACartDrawnPastZeroIsReleasedAsAnOverpack: the release
// declares the seat's count as the Edge holds it, below 0, and Core records
// the overpack.
//
// Scar: the Edge clamped the release's count to 0, and Core refused a
// negative one.
func TestScenario_H_R6_ACartDrawnPastZeroIsReleasedAsAnOverpack(t *testing.T) {
	t.Parallel()
	w := newDeclRig(t, "SCN-H-R6", 1)
	w.strokes(2)
	w.shipLog()
	declared := w.edgeRuntime().RemainingUOPCached
	if declared != -1 {
		t.Fatalf("the Edge's seat after two strokes on a cart of 1 = %d, want -1", declared)
	}
	if got, _ := w.coreBin(); got != -1 {
		t.Fatalf("Core's count after the two strokes = %d, want -1", got)
	}

	// The release's order holds the cart (the rig let it go for a person's
	// load), and the release declares the count at the row of the station's
	// log the Edge read it at.
	coreharness.ClaimBinForTest(t, w.core, w.binID, w.order.ID)
	at := w.head()
	fence := &service.ReleaseFence{Station: handoffStation,
		Log: &service.LogAnchor{Station: handoffStation, Era: at.Era, ID: at.ID}}
	if err := w.manifest.SyncOrClearForReleasedFenced(w.binID, w.order.ID, &declared,
		protocol.DispositionReleasePartial, "operator", fence); err != nil {
		t.Fatalf("the release declaring %d: %v (want it written as 0 and recorded)", declared, err)
	}
	if got, _ := w.coreBin(); got != 0 {
		t.Errorf("Core uop_remaining after the release = %d, want 0", got)
	}
	var (
		op       string
		before   int
		after    int
		declSeen int
	)
	testutil.MustNoErr(t, w.core.QueryRow(`SELECT op, before_uop, after_uop, (detail->>'declared')::int FROM bin_uop_ledger
		WHERE bin_id=$1 AND op LIKE 'released%' ORDER BY id DESC LIMIT 1`, w.binID).Scan(&op, &before, &after, &declSeen), "the release's ledger row")
	if op != "released_overpack" || before != -1 || after != 0 || declSeen != -1 {
		t.Errorf("the release's row = %s %d -> %d declared %d, want released_overpack -1 -> 0 declared -1", op, before, after, declSeen)
	}
	entries, err := w.core.ListEntityAudit("bin", w.binID)
	testutil.MustNoErr(t, err, "the bin's audit")
	line := ""
	for _, e := range entries {
		if strings.HasPrefix(e.Action, "released") {
			line = e.Action + ": " + e.NewValue
			break
		}
	}
	if !strings.Contains(line, "released at 0 (overpack 1)") {
		t.Errorf("the bins page's timeline reads %q, want \"released at 0 (overpack 1)\"", line)
	}
}
