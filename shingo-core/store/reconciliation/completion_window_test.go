package reconciliation

// Internal tests of the package's pure parts, exercised here rather than behind
// a docker tag: countRecent, the whole of the windowing rule (the query that
// feeds it is covered in reconciliation_test.go), stationDwellRow, and the
// queue-cause literals.

import (
	"testing"
	"time"

	"shingo/protocol"
)

// TestCountRecent_ExcludesAnomaliesOlderThanTheWindow pins that only completion
// anomalies inside CompletionAnomalyWindow count toward the verdict, and that a
// fresh one among stale ones still does.
//
// Scar: at Springfield ten anomalies, every order created and completed in one
// week, held the health strip red for four months while database, fleet and
// messaging were up: an unbounded count latched the verdict on the oldest one.
func TestCountRecent_ExcludesAnomaliesOlderThanTheWindow(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)

	at := func(d time.Duration) *time.Time {
		v := now.Add(d)
		return &v
	}

	// The scar's shape: ten anomalies, every one four months old.
	old := make([]*CompletionAnomaly, 0, 10)
	for i := range 10 {
		old = append(old, &CompletionAnomaly{OrderID: int64(i), ObservedAt: at(-120 * 24 * time.Hour)})
	}
	if got := countRecent(old, now, CompletionAnomalyWindow); got != 0 {
		t.Fatalf("ten four-month-old anomalies: got %d in window, want 0", got)
	}

	// And the case the window must NOT suppress: something wrong right now.
	fresh := []*CompletionAnomaly{
		{OrderID: 100, ObservedAt: at(-time.Hour)},
		{OrderID: 101, ObservedAt: at(-23 * time.Hour)},
	}
	if got := countRecent(append(old, fresh...), now, CompletionAnomalyWindow); got != 2 {
		t.Fatalf("two fresh among ten stale: got %d, want 2", got)
	}
}

func TestCountRecent_BoundaryAndMissingTimestamp(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time {
		v := now.Add(d)
		return &v
	}

	// Exactly at the cutoff is OUT — the window is "after the cutoff", and a
	// row sitting precisely on a 24h boundary is the older reading.
	edge := []*CompletionAnomaly{{ObservedAt: at(-CompletionAnomalyWindow)}}
	if got := countRecent(edge, now, CompletionAnomalyWindow); got != 0 {
		t.Fatalf("anomaly exactly at the cutoff: got %d, want 0", got)
	}
	if got := countRecent([]*CompletionAnomaly{{ObservedAt: at(-CompletionAnomalyWindow + time.Second)}}, now, CompletionAnomalyWindow); got != 1 {
		t.Fatalf("anomaly one second inside the cutoff: got %d, want 1", got)
	}

	// A NULL timestamp counts as recent. Dropping it would render an unknown
	// age as health, which is the failure this panel exists to catch — so the
	// unsafe direction is the one that is asserted.
	if got := countRecent([]*CompletionAnomaly{{OrderID: 1}}, now, CompletionAnomalyWindow); got != 1 {
		t.Fatalf("anomaly with no timestamp: got %d, want 1 (unknown must not read as healthy)", got)
	}
}

// TestStationDwellCauseLiteralsMatchDispatch pins this package's copies of two
// queue-cause strings it must recognise and cannot import (dispatch imports
// store); TestQueueCause_ValuesAreUnchanged holds dispatch's constants to the
// same strings. A silent drift would drop every dwelling station wait to the
// generic active_order_stuck row, sending an operator to find a robot fault
// when somebody needs to press Release (TestStationDwellRow_OnlyAStagedStationWaitIsADwell).
//
// MUTATION: change causeStationWaitLiteral to "station_wait"; this fires
// naming both spellings.
func TestStationDwellCauseLiteralsMatchDispatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ got, want string }{
		{causeStationWaitLiteral, "station-wait"},
		{causeSwapPartnerFinishedLiteral, "swap-partner-finished"},
	} {
		if tc.got != tc.want {
			t.Errorf("cause literal = %q, want %q — this must equal the dispatch constant of the "+
				"same name, which is what actually gets written on the order row", tc.got, tc.want)
		}
	}
}

// TestStationDwellRow_OnlyAStagedStationWaitIsADwell pins stationDwellRow: a
// staged order under station-wait or swap-partner-finished is a dwell with its
// own sentence, told to the station; the same cause on any other status, and
// any other cause on a staged order, is the ordinary stuck row.
//
// Scar: a staged order once stood four sim-hours holding a robot under a bare
// station-wait, read as an ordinary stuck order, and two investigations looked
// for a fence refusing it; nobody had been told it was their turn.
func TestStationDwellRow_OnlyAStagedStationWaitIsADwell(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status protocol.Status
		cause  string
		issue  string // "": the ordinary stuck row
	}{
		{protocol.StatusStaged, causeStationWaitLiteral, "station_wait_dwelling"},
		{protocol.StatusStaged, causeSwapPartnerFinishedLiteral, "swap_survivor_dwelling"},
		{protocol.StatusDispatched, causeStationWaitLiteral, ""},
		{protocol.StatusInTransit, causeSwapPartnerFinishedLiteral, ""},
		{protocol.StatusStaged, "lane-held-dig", ""},
	} {
		issue, action, detail, ok := stationDwellRow(string(tc.status), tc.cause)
		if ok != (tc.issue != "") || issue != tc.issue {
			t.Errorf("stationDwellRow(%s, %s) = %q (ok %v), want %q", tc.status, tc.cause, issue, ok, tc.issue)
			continue
		}
		if ok && (action != "tell_the_station" || detail == "") {
			t.Errorf("stationDwellRow(%s, %s): action %q, detail %q; want tell_the_station and a sentence",
				tc.status, tc.cause, action, detail)
		}
	}
}

// TestMaterialWaitCauseLiteralsMatchDispatch pins this package's copies of the
// material-wait causes to fixed strings (dispatch imports store, so they cannot
// be imported), and holds the alarm families out of the set. No dispatch test
// holds dispatch's constants to this set, so a rename on that side passes here:
// the renamed cause would drop to the 30-minute bound, and the board would flag
// every ordinary material wait.
func TestMaterialWaitCauseLiteralsMatchDispatch(t *testing.T) {
	t.Parallel()
	want := []string{
		"finder-node-empty",
		"finder-group-empty",
		"finder-pool-empty",
		"finder-plant-empty",
		"finder-no-full-carrier",
		"reserve-holding",
	}
	if len(materialWaitCauseLiterals) != len(want) {
		t.Fatalf("material-wait causes = %v, want %v.\nAdding one is a decision about which waits "+
			"may last a shift; state it where the list is declared.", materialWaitCauseLiterals, want)
	}
	for i := range want {
		if materialWaitCauseLiterals[i] != want[i] {
			t.Errorf("material-wait cause[%d] = %q, want %q — this must equal the dispatch constant "+
				"of the same name, which is what actually gets written on the order row",
				i, materialWaitCauseLiterals[i], want[i])
		}
	}
	// The resolver's two causes, which take the long bound only under the
	// material code — same contract, same reason to pin the strings.
	if got := materialWaitResolverCauseLiterals; len(got) != 2 || got[0] != "intake-resolve" || got[1] != "ngrp-resolve" {
		t.Errorf("resolver material-wait causes = %v, want [intake-resolve ngrp-resolve] — each must equal "+
			"its dispatch constant (CauseIntakeResolve, CauseNGRPResolve)", got)
	}
	// AND THE ALARM FAMILIES STAY OUT. These are the ones the record names by
	// hand: an outage must never read as a shortage, and a resting claim-failed
	// is the anomaly rather than a wait.
	for _, banned := range []string{
		"read-failed", "claim-failed", "held-bin-missing", "lock-race",
		"finder-accessibility-unreadable", "finder-source-unreadable",
	} {
		for _, got := range materialWaitCauseLiterals {
			if got == banned {
				t.Errorf("%q is in the material-wait set. It is not a shortage — it is Core "+
					"declining to answer or a hold that broke, and two hours of silence on it "+
					"is two hours nobody is told", banned)
			}
		}
	}
}
