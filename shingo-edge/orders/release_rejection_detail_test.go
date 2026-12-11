package orders

import (
	"strings"
	"testing"

	"shingoedge/store/orders"
)

// TestReleaseRejectionDetail_NamesTheBlockerInsteadOfAdvisingRetry: with Core's
// queue reason on the row the sentence names the blocker and offers no retry,
// since a press would fail the same way until it clears.
//
// Scar: the message handler, which never loads the order, once appended "Click
// release to retry." to every rejection, so the operator pressed, it failed the
// same way, and the message said to press it again.
func TestReleaseRejectionDetail_NamesTheBlockerInsteadOfAdvisingRetry(t *testing.T) {
	t.Parallel()
	order := &orders.Order{
		QueueReason: "no empty slot at SMN_029",
		QueueCode:   "no_slot",
	}
	got := releaseRejectionDetail(order, "leg is not releasable")

	if !strings.Contains(got, "no empty slot at SMN_029") {
		t.Errorf("the sentence does not name the blocker Core told us about.\nGot: %q", got)
	}
	if !strings.Contains(got, "no_slot") {
		t.Errorf("the sentence drops the structured queue code.\nGot: %q", got)
	}
	if strings.Contains(got, "Click release to retry") {
		t.Errorf("the sentence still advises a retry that will be refused identically until the "+
			"blocker clears. When we know why it is blocked, say so instead.\nGot: %q", got)
	}
	if !strings.Contains(got, "Release again once that clears") {
		t.Errorf("the sentence should say what WOULD make a retry work.\nGot: %q", got)
	}
}

// When Core has given us no account of the blocker, "click release to retry" is
// honest — trying again genuinely is how you find out.
func TestReleaseRejectionDetail_AdvisesRetryWhenTheBlockerIsUnknown(t *testing.T) {
	t.Parallel()
	got := releaseRejectionDetail(&orders.Order{}, "leg is not releasable")

	if !strings.Contains(got, "Click release to retry") {
		t.Errorf("with no queue reason on the order there is nothing better to say than retry.\nGot: %q", got)
	}
	if strings.Contains(got, "Blocked by") {
		t.Errorf("named a blocker it does not have.\nGot: %q", got)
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
