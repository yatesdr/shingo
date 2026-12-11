package uop

import (
	"testing"

	"shingoedge/store/processes"
)

// TestComputeReleaseRemainingUOP_CaptureLineside_UnresolvableBin pins the &0
// fallback: a PULL PARTS LINESIDE release (captures present) whose bin did not
// resolve returns &0, so Core's SyncOrClearForReleased(0) still clears the
// manifest; with a resolved bin it returns nil, and the capture_reduction
// delta is the only writer. RELEASE EMPTY (no captures) returns &0 either way.
//
// Scar: the capture once dropped its capture_reduction silently when the
// caller could not resolve a bin id, and it shipped to a plant: the bin row
// kept its count after the release. The fallback clears it, and the capture
// logs the missing bin (CaptureToLineside).
func TestComputeReleaseRemainingUOP_CaptureLineside_UnresolvableBin(t *testing.T) {
	t.Parallel()
	rt := &processes.RuntimeState{RemainingUOPCached: 96}
	disp := ReleaseDisposition{
		Mode:            DispositionCaptureLineside,
		LinesideCapture: map[string]int{"PART-A": 96},
	}

	t.Run("resolved_bin_id_zero_returns_zero_legacy_wipe", func(t *testing.T) {
		got := ComputeReleaseRemainingUOP(disp, rt, 0)
		if got == nil {
			t.Fatalf("got nil, want &0 — fallback wipe must fire when bin is unresolvable")
		}
		if *got != 0 {
			t.Errorf("got *%d, want *0", *got)
		}
	})

	t.Run("resolved_bin_id_positive_returns_nil_delta_path", func(t *testing.T) {
		got := ComputeReleaseRemainingUOP(disp, rt, 9001)
		if got != nil {
			t.Errorf("got *%d, want nil — delta path is the writer when bin resolves", *got)
		}
	})

	t.Run("empty_captures_keeps_release_empty_wipe", func(t *testing.T) {
		// RELEASE EMPTY (no captures) returns &0 whatever the bin.
		emptyDisp := ReleaseDisposition{Mode: DispositionCaptureLineside}
		got := ComputeReleaseRemainingUOP(emptyDisp, rt, 0)
		if got == nil || *got != 0 {
			t.Errorf("got %v, want &0 — RELEASE EMPTY must keep the legacy wipe", got)
		}
		got2 := ComputeReleaseRemainingUOP(emptyDisp, rt, 9001)
		if got2 == nil || *got2 != 0 {
			t.Errorf("got %v, want &0 — RELEASE EMPTY must keep the legacy wipe even with resolved bin", got2)
		}
	})
}
