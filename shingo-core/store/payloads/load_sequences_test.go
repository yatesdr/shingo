//go:build docker

package payloads_test

import (
	"reflect"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store/payloads"
)

// TestPayload_AdvancedLoadSequenceDefaultsEmpty pins the "empty = normal load"
// contract at the storage layer: a payload created without the field round-trips
// as an empty string, not NULL (the column is NOT NULL with an empty default).
func TestPayload_AdvancedLoadSequenceDefaultsEmpty(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t).DB

	p := &payloads.Payload{Code: "PC-ALS-1", Description: "default check"}
	testutil.MustNoErr(t, payloads.Create(db, p), "create")

	got, err := payloads.Get(db, p.ID)
	testutil.MustNoErr(t, err, "get")
	if got.AdvancedLoadSequence != "" {
		t.Errorf("AdvancedLoadSequence = %q, want empty", got.AdvancedLoadSequence)
	}
}

// TestPayload_AdvancedLoadSequenceRoundTrips pins that a set value persists
// through Create/Update/Get.
func TestPayload_AdvancedLoadSequenceRoundTrips(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t).DB

	p := &payloads.Payload{Code: "PC-ALS-2", AdvancedLoadSequence: "Child cart interlock"}
	testutil.MustNoErr(t, payloads.Create(db, p), "create")
	got, err := payloads.Get(db, p.ID)
	testutil.MustNoErr(t, err, "get after create")
	if got.AdvancedLoadSequence != "Child cart interlock" {
		t.Fatalf("after create = %q, want Child cart interlock", got.AdvancedLoadSequence)
	}

	got.AdvancedLoadSequence = ""
	testutil.MustNoErr(t, payloads.Update(db, got), "update to empty")
	got2, err := payloads.Get(db, p.ID)
	testutil.MustNoErr(t, err, "get after update")
	if got2.AdvancedLoadSequence != "" {
		t.Errorf("after clearing = %q, want empty", got2.AdvancedLoadSequence)
	}
}

// TestLoadSequences_Seeded pins the baseline's seed: the registry maps "Child
// cart interlock" to its four task names, in order.
func TestLoadSequences_Seeded(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t).DB

	seq, err := payloads.GetLoadSequence(db, "Child cart interlock")
	testutil.MustNoErr(t, err, "get seeded sequence")
	if seq == nil {
		t.Fatal("seeded sequence 'Child cart interlock' missing")
	}
	want := []string{"Go_AP1", "Spin_90", "load", "Spin_inverse_90"}
	if !reflect.DeepEqual(seq.TaskNames, want) {
		t.Errorf("TaskNames = %v, want %v (evidence-doc order)", seq.TaskNames, want)
	}

	names, err := payloads.ListLoadSequenceNames(db)
	testutil.MustNoErr(t, err, "list names")
	var found bool
	for _, n := range names {
		if n == "Child cart interlock" {
			found = true
		}
	}
	if !found {
		t.Errorf("ListLoadSequenceNames = %v, want it to include the seeded sequence", names)
	}
}

// TestLoadSequences_TheSeedLiftsAtItsLoadAndTheCheckHoldsTheIndex: the seeded
// "Child cart interlock" lifts at index 2, its "load", as GetLoadSequence reads
// it, and load_sequences_lift_at_in_task_names refuses an index outside
// task_names (4 on a four-name sequence, and -1) while a legal one lands. No Go
// code writes this table; an engineer edits it by hand, so the CHECK is the
// guard.
func TestLoadSequences_TheSeedLiftsAtItsLoadAndTheCheckHoldsTheIndex(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t).DB

	seq, err := payloads.GetLoadSequence(db, "Child cart interlock")
	testutil.MustNoErr(t, err, "get seeded sequence")
	if seq == nil {
		t.Fatal("seeded sequence 'Child cart interlock' missing")
	}
	if seq.LiftAt != 2 || seq.TaskNames[seq.LiftAt] != "load" {
		t.Errorf("the seed lifts at %d of %v, want 2, its load", seq.LiftAt, seq.TaskNames)
	}

	for _, bad := range []int{4, -1} {
		_, err := db.Exec(`UPDATE load_sequences SET lift_at = $1 WHERE name = 'Child cart interlock'`, bad)
		if err == nil || !strings.Contains(err.Error(), "load_sequences_lift_at_in_task_names") {
			t.Errorf("lift_at %d on a four-name sequence: %v, want the CHECK's refusal", bad, err)
		}
	}
	// A legal index lands, so the refusals above are the CHECK's and nothing else's.
	_, err = db.Exec(`UPDATE load_sequences SET lift_at = 3 WHERE name = 'Child cart interlock'`)
	testutil.MustNoErr(t, err, "lift_at 3, the last name")
}

// TestGetLoadSequence_Unknown pins that an unregistered name is (nil, nil) — a
// "no such sequence" signal, not an error — so validation can reject it cleanly.
func TestGetLoadSequence_Unknown(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t).DB

	seq, err := payloads.GetLoadSequence(db, "Not A Real Sequence")
	testutil.MustNoErr(t, err, "get unknown")
	if seq != nil {
		t.Errorf("unknown sequence = %+v, want nil", seq)
	}
}

// Compile-time guard: the domain alias carries the new field (a positional
// regression would surface here rather than as a silent scan mismatch).
var _ = domain.Payload{AdvancedLoadSequence: ""}
