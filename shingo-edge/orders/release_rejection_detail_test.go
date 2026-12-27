package orders

import (
	"strings"
	"testing"

	"shingoedge/store/orders"
)

// TestReleaseRejectionDetail_NamesTheBlocker: with Core's queue reason on the row
// the sentence names what blocks the order, and it advises no retry: RELEASE is
// offered beside it, and a press fails the same way until that clears.
//
// Scar: the message handler, which never loads the order, once appended "Click
// release to retry." to every rejection, so the operator pressed, it failed the
// same way, and the message said to press it again.
func TestReleaseRejectionDetail_NamesTheBlocker(t *testing.T) {
	t.Parallel()
	for waits, want := range map[string]string{
		"":                         "RELEASE refused: leg is not releasable",
		"no empty slot at SMN_029": "RELEASE refused: leg is not releasable; no empty slot at SMN_029",
	} {
		if got := releaseRejectionDetail(&orders.Order{QueueReason: waits}, "leg is not releasable"); got != want {
			t.Errorf("waiting for %q: %q, want %q", waits, got, want)
		}
	}
}

// An empty Core detail must not produce a dangling colon.
func TestReleaseRejectionDetail_EmptyCoreDetailReadsCleanly(t *testing.T) {
	t.Parallel()
	got := releaseRejectionDetail(&orders.Order{}, "")
	if strings.Contains(got, ": .") || strings.Contains(got, "release: ") {
		t.Errorf("empty Core detail left a dangling separator.\nGot: %q", got)
	}
}
