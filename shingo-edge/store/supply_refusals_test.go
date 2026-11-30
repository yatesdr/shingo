package store

import (
	"errors"
	"testing"
)

// supply_refusals_test.go: the storage half of the loader-to-cell refusal
// channel. These run once, not once per board layout: a shared window's payload
// card and a dedicated home's position card reach the same key, and nothing
// below that join can tell the layouts apart. The layout tests belong on the
// card.

func TestSupplyRefusal_OpenIsIdempotentOnTheCard(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	if err := db.OpenSupplyRefusal("SMN_014", "PART-A", "Bin Loader"); err != nil {
		t.Fatalf("first refusal: %v", err)
	}
	first, err := db.GetSupplyRefusal("SMN_014", "PART-A")
	if err != nil {
		t.Fatalf("get after first: %v", err)
	}

	// A second press is the same statement said twice — not a new one. It must
	// not mint a second row, and it must not restart the clock on the first: the
	// refusal that stands is the one already made, and its timestamp is what the
	// cell was told.
	if err := db.OpenSupplyRefusal("SMN_014", "PART-A", "Someone Else"); err != nil {
		t.Fatalf("second refusal: %v", err)
	}
	second, err := db.GetSupplyRefusal("SMN_014", "PART-A")
	if err != nil {
		t.Fatalf("get after second: %v", err)
	}
	if !second.RefusedAt.Equal(first.RefusedAt) {
		t.Errorf("refused_at moved on a second press: %v → %v", first.RefusedAt, second.RefusedAt)
	}
	if second.RefusedBy != first.RefusedBy {
		t.Errorf("refused_by overwritten on a second press: %q → %q", first.RefusedBy, second.RefusedBy)
	}

	open, err := db.ListOpenSupplyRefusals()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(open) != 1 {
		t.Errorf("got %d open rows, want exactly 1 — the card is the key", len(open))
	}
}

func TestSupplyRefusal_KeyIsTheCardNotThePayload(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	// The same payload refused at two different windows is two statements by two
	// people about two racks. "SMN_014 says no" is not "the loader says no".
	for _, node := range []string{"SMN_014", "SMN_015"} {
		if err := db.OpenSupplyRefusal(node, "PART-A", "Bin Loader"); err != nil {
			t.Fatalf("refuse at %s: %v", node, err)
		}
	}
	open, err := db.ListOpenSupplyRefusals()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(open) != 2 {
		t.Fatalf("got %d rows, want 2 — one per (window, payload)", len(open))
	}

	// And clearing one must not clear the other.
	if _, err := db.DeleteSupplyRefusal("SMN_014", "PART-A"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := db.GetSupplyRefusal("SMN_015", "PART-A"); err != nil {
		t.Errorf("the other window's refusal was cleared too: %v", err)
	}
}

func TestSupplyRefusal_AckRecordsFirstAnswerOnly(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	if err := db.OpenSupplyRefusal("SMN_014", "PART-A", "Bin Loader"); err != nil {
		t.Fatalf("refuse: %v", err)
	}

	// ack_at IS NULL is a real state: told, not answered.
	before, _ := db.GetSupplyRefusal("SMN_014", "PART-A")
	if before.Answered() {
		t.Fatal("a fresh refusal reports as answered")
	}

	ok, err := db.AckSupplyRefusal("SMN_014", "PART-A", "wait", "SNF2")
	if err != nil || !ok {
		t.Fatalf("first ack: ok=%v err=%v", ok, err)
	}
	after, _ := db.GetSupplyRefusal("SMN_014", "PART-A")
	if !after.Answered() || after.AckChoice != "wait" || after.AckProcessID != "SNF2" {
		t.Errorf("ack not recorded: answered=%v choice=%q process=%q",
			after.Answered(), after.AckChoice, after.AckProcessID)
	}

	// A second answer can only be a double-tap or a second tab on the same
	// board. The operator's first answer is the real one, and the caller is told
	// it did not take rather than being handed a silent success.
	ok, err = db.AckSupplyRefusal("SMN_014", "PART-A", "changeover", "SNF3")
	if err != nil {
		t.Fatalf("second ack errored: %v", err)
	}
	if ok {
		t.Error("second ack reported as recorded — first answer must win")
	}
	final, _ := db.GetSupplyRefusal("SMN_014", "PART-A")
	if final.AckChoice != "wait" || final.AckProcessID != "SNF2" {
		t.Errorf("second ack overwrote the first: choice=%q process=%q",
			final.AckChoice, final.AckProcessID)
	}
}

func TestSupplyRefusal_DeleteTakesTheAckWithIt(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	if err := db.OpenSupplyRefusal("SMN_014", "PART-A", "Bin Loader"); err != nil {
		t.Fatalf("refuse: %v", err)
	}
	if _, err := db.AckSupplyRefusal("SMN_014", "PART-A", "wait", "SNF2"); err != nil {
		t.Fatalf("ack: %v", err)
	}
	if deleted, err := db.DeleteSupplyRefusal("SMN_014", "PART-A"); err != nil || !deleted {
		t.Fatalf("delete: deleted=%v err=%v, want true, nil", deleted, err)
	}
	if _, err := db.GetSupplyRefusal("SMN_014", "PART-A"); !errors.Is(err, ErrNoOpenRefusal) {
		t.Fatalf("row survived the delete: %v", err)
	}

	// THE POINT OF THE TEST. A row left behind carrying ack_choice='wait' would
	// make the NEXT refusal look already-answered, and the cell's modal — which
	// fires on "refused and not yet answered" — would never fire again for that
	// card. Both endings delete: a LOAD (the parts arrived) and UNDO (mis-tap).
	if err := db.OpenSupplyRefusal("SMN_014", "PART-A", "Bin Loader"); err != nil {
		t.Fatalf("re-refuse: %v", err)
	}
	again, err := db.GetSupplyRefusal("SMN_014", "PART-A")
	if err != nil {
		t.Fatalf("get after re-refuse: %v", err)
	}
	if again.Answered() {
		t.Error("a NEW refusal came back already-answered — the previous ack outlived its " +
			"refusal and the cell would never be asked again")
	}
}

func TestSupplyRefusal_DeleteIsHarmlessWhenNothingIsOpen(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	// The clear-on-load hook fires on every LOAD at a window, and almost every
	// load happens with no refusal standing. That must be a cheap no-op, not an
	// error the caller has to filter.
	if deleted, err := db.DeleteSupplyRefusal("SMN_014", "PART-A"); err != nil || deleted {
		t.Errorf("delete with nothing open: deleted=%v err=%v, want false, nil", deleted, err)
	}
}
