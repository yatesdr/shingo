package service

import (
	"errors"
	"strings"
	"testing"
)

// TestFolderShadow_CountsTheFalsePositivesNotTheTruePositives pins the
// window's polarity, which reading the instrument cannot check: a firing on a
// coordinator (its NULL bin_id correct) is the counted false positive, and a
// firing on an ordinary order is the site being right.
//
// Scar: NoteFolderShadow once took a binIDIsNil parameter that every caller,
// inside its own nil branch, passed as true, so its test reduced to the
// negation of OrderOwnsNoCargo's answer and counted the firings that were
// right while staying silent on every coordinator; on the rig twelve
// coordinator firings read "Core degraded" all run with no real defect.
func TestFolderShadow_CountsTheFalsePositivesNotTheTruePositives(t *testing.T) {
	ResetFolderShadow()
	t.Cleanup(ResetFolderShadow)

	// A coordinator: owns legs, NULL bin_id is correct, the site was WRONG.
	NoteFolderShadow(FolderSiteDeliverySettle, 1, true, nil)
	// An ordinary order: no legs, NULL bin_id is a real fault, the site was RIGHT.
	NoteFolderShadow(FolderSiteDeliverySettle, 2, false, nil)
	NoteFolderShadow(FolderSiteDeliverySettle, 3, false, nil)

	if got := FolderShadowTally()[FolderSiteDeliverySettle]; got != 1 {
		t.Errorf("coordinator (false-positive) count = %d, want 1. This is the number the cutover "+
			"quotes; if it is 2 the polarity has inverted again and the window is measuring the "+
			"firings that were correct", got)
	}
	if got := FolderShadowOrdinary()[FolderSiteDeliverySettle]; got != 2 {
		t.Errorf("ordinary (true-positive) count = %d, want 2. The cutover has to KEEP these — a "+
			"predicate swap that dropped them too would trade a noisy guard for no guard", got)
	}
	if got := FolderShadowSampled()[FolderSiteDeliverySettle]; got != 3 {
		t.Errorf("sampled = %d, want 3", got)
	}
}

// TestFolderShadow_AnUnreadableRowIsNotAnAnswer: a read failure counts as a
// sample that could not be taken and lands in NEITHER column. Folding "I could
// not ask" into either one is how a window comes back clean because it went
// blind.
func TestFolderShadow_AnUnreadableRowIsNotAnAnswer(t *testing.T) {
	ResetFolderShadow()
	t.Cleanup(ResetFolderShadow)

	NoteFolderShadow(FolderSiteRecoveryReapply, 7, false, errors.New("db down"))

	if got := FolderShadowTally()[FolderSiteRecoveryReapply]; got != 0 {
		t.Errorf("coordinator count = %d, want 0 on a read failure", got)
	}
	if got := FolderShadowOrdinary()[FolderSiteRecoveryReapply]; got != 0 {
		t.Errorf("ordinary count = %d, want 0 on a read failure — the isCoordinator argument is "+
			"undefined when the read failed and must not be believed", got)
	}
	if got := FolderShadowSampled()[FolderSiteRecoveryReapply]; got != 1 {
		t.Errorf("sampled = %d, want 1 — the attempt happened and the window is one short here", got)
	}
}

// TestFolderShadow_UnsampledIsNotClean: a site nothing reached and a site that
// never fired wrongly both produce a zero, and those are opposite conclusions.
// The report has to make them look different, or the cutover reads "clean" off
// a path the run never exercised.
func TestFolderShadow_UnsampledIsNotClean(t *testing.T) {
	ResetFolderShadow()
	t.Cleanup(ResetFolderShadow)

	if got := FolderShadowLine(); got != "NO SITE SAMPLED YET" {
		t.Errorf("empty window line = %q, want the explicit no-sample sentence", got)
	}
	if r := FolderShadowReport(); !strings.Contains(r, "NO SITE WAS SAMPLED") {
		t.Errorf("empty window report does not say so:\n%s", r)
	}

	NoteFolderShadow(FolderSiteRecoveryReapply, 9, false, nil)
	r := FolderShadowReport()
	if !strings.Contains(r, "1 sampled") {
		t.Errorf("report omits the sampled count, so a zero cannot be read:\n%s", r)
	}
	if strings.Contains(FolderShadowLine(), "NO SITE SAMPLED") {
		t.Error("the line still claims nothing was sampled after a sample")
	}
}
