package dispatch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// verdict_names_cause_test.go — the arm that decides is the arm that names: each
// refusal's cause is carried from the decision, not classified a second time by
// the caller that parks the order, from its own second read.
//
//	dig blocker    digBlockerCause decides, laneClearResult.blockerCause carries it,
//	               and the readers read the field
//	lane mouth     laneAdmission carries the cause: mouths are the state that moves
//	               between two reads
//	storage slot   StorageDropoff carries the cause, so a hard database error does
//	               not park as "the destination slot is contended"
//
// A source test: no fixture can prove a second classifier does not exist, and the
// failure it guards is two answers that agree until they do not.

// TestDigBlockerCauseIsDecidedOnceScan pins the four→one collapse. The two
// constants may be MENTIONED anywhere (a releaser row, a doc, a test), but the
// fork that chooses between them belongs to digBlockerCause alone.
func TestDigBlockerCauseIsDecidedOnceScan(t *testing.T) {
	t.Parallel()

	// The decider, plus the files allowed to name a specific member for a reason
	// other than forking on it.
	allowed := map[string]string{
		"dispatcher.go": "digBlockerCause itself — the one place that reads a claimed refusal " +
			"apart from a promised one",
		"lane_clear_dig.go": "the PRODUCER: it calls digBlockerCause once and stores the answer on " +
			"laneClearResult.blockerCause, plus the pre-check arm, which catches only hard claims " +
			"by construction (binIsUnclaimed reads a claim; a promise is not one)",
		"queue_cause.go":     "the constants' own declarations and their doc comments",
		"queue_releasers.go": "the releaser rows, which describe what ends each wait",
	}

	entries, err := os.ReadDir(".")
	testutil.MustNoErr(t, err, "read the dispatch package")
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if _, known := allowed[name]; known {
			continue
		}
		src, rErr := os.ReadFile(filepath.Clean(name))
		if rErr != nil {
			t.Fatalf("read %s: %v", name, rErr)
		}
		body := string(src)
		if strings.Contains(body, "CauseDigBlockerPromised") && strings.Contains(body, "CauseDigBlockerClaimed") {
			t.Errorf("%s names BOTH dig-blocker causes, which is what forking on them looks like, "+
				"and it is not the decider.\n"+
				"A claimed blocker is waiting out a robot's drive; a promised one (the ranked take) "+
				"is waiting on a holder that has no robot at all. Four arms used to choose between "+
				"them in four sets of words, off one fact. Read laneClearResult.blockerCause, which "+
				"the producer set from digBlockerCause — or, if you hold the typed error and no "+
				"result, call digBlockerCause. Then say here why this file is different.", name)
		}
	}
}

// TestRefusalClassifiersAreNotReimplementedScan pins the other two collapses by
// their inputs: a caller that has a verdict must not go back to the store to
// work out what the verdict already said.
func TestRefusalClassifiersAreNotReimplementedScan(t *testing.T) {
	t.Parallel()

	// symbol -> the file that owns the classification, and why.
	owners := map[string]struct{ file, why string }{
		"causeForLaneHolds(": {"lane_gate.go",
			"acquireOrderLanes calls it at the refusal, in the same breath as the rollback, and " +
				"returns the answer on laneAdmission. A caller that calls it again is taking a " +
				"SECOND read of lane mouth state that has already moved on"},
		"causeForStorageDropoff(": {"store_slot.go",
			"ReserveStorageDropoff calls it and returns the answer on StorageDropoff.Cause. " +
				"Re-deriving it is what parked a failed database read as slot contention"},
	}

	entries, err := os.ReadDir(".")
	testutil.MustNoErr(t, err, "read the dispatch package")
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, rErr := os.ReadFile(filepath.Clean(name))
		if rErr != nil {
			t.Fatalf("read %s: %v", name, rErr)
		}
		body := string(src)
		for sym, owner := range owners {
			if name == owner.file || !strings.Contains(body, sym) {
				continue
			}
			t.Errorf("%s calls %s, which belongs to %s.\n%s", name, sym, owner.file, owner.why)
		}
	}
}
