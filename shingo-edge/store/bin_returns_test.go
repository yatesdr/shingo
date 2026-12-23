package store

import (
	"slices"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// TestBinReturnSupersedes pins the precedence rule as a table: returned is
// final and wins over what stands, whenever Core said it; between returning and
// held the one Core said last stands, a repeat of the same notice included; an
// unknown state never wins.
func TestBinReturnSupersedes(t *testing.T) {
	t.Parallel()
	const (
		ing = protocol.BinReturnReturning
		ed  = protocol.BinReturnReturned
		hd  = protocol.BinReturnHeld
	)
	const before, same, after = -time.Minute, 0, time.Minute
	cases := []struct {
		stored, incoming string
		said             time.Duration // when Core said incoming, from stored
		want             bool
	}{
		{ing, ing, after, true},
		{ing, ing, same, true},
		{ing, hd, after, true},
		{ing, hd, before, false},
		{ing, ed, after, true},
		{ing, ed, before, true},
		{hd, ing, after, true},
		{hd, ing, before, false},
		{hd, hd, after, true},
		{hd, ed, after, true},
		{hd, ed, before, true},
		{ed, ing, after, false},
		{ed, hd, after, false},
		{ed, ed, after, true},
		{ing, "bogus", after, false},
		{ed, "", after, false},
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, c := range cases {
		stored := BinReturn{State: c.stored, UpdatedAt: at}
		if got := BinReturnSupersedes(stored, BinReturn{State: c.incoming, UpdatedAt: at.Add(c.said)}); got != c.want {
			t.Errorf("%q said %v from a stored %q: supersedes = %v, want %v", c.incoming, c.said, c.stored, got, c.want)
		}
	}
}

// TestUpsertBinReturn_OutOfOrderArrivalKeepsTheFinalState drives the rule
// through the table: a returned that lands before its returning stays
// returned, and the later held does not displace it either.
func TestUpsertBinReturn_OutOfOrderArrivalKeepsTheFinalState(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	put := func(state, dest string) bool {
		t.Helper()
		ok, err := db.UpsertBinReturn(BinReturn{OrderUUID: "edge-cancelled-1", BinLabel: "BIN-7",
			State: state, Destination: dest})
		if err != nil {
			t.Fatalf("upsert %s: %v", state, err)
		}
		return ok
	}
	if !put(protocol.BinReturnReturned, "SMN_001") {
		t.Fatal("first notice was not written")
	}
	if put(protocol.BinReturnReturning, "SMN_002") {
		t.Error("a late returning overwrote returned")
	}
	if put(protocol.BinReturnHeld, "") {
		t.Error("a held overwrote returned")
	}

	got, err := db.BinReturnsForOrders([]string{"edge-cancelled-1", "unknown"})
	testutil.MustNoErr(t, err, "read")
	rs := got["edge-cancelled-1"]
	if len(rs) != 1 || rs[0].State != protocol.BinReturnReturned || rs[0].Destination != "SMN_001" || rs[0].BinLabel != "BIN-7" {
		t.Errorf("stored rows = %+v, want one, returned to SMN_001", rs)
	}
	if _, ok := got["unknown"]; ok {
		t.Error("an order with no notice came back with a row")
	}
	if _, err := db.UpsertBinReturn(BinReturn{OrderUUID: "x", State: "bogus"}); err == nil {
		t.Error("an unknown state was accepted")
	}
}

// TestUpsertBinReturn_EachBinOfAnOrderKeepsItsOwnState: the precedence rule
// holds per bin. An order that left two bins keeps a notice for each, in
// bin-label order: the second bin's returning is written beside the first
// bin's returned, and a late returning for the first bin still does not
// displace its returned.
func TestUpsertBinReturn_EachBinOfAnOrderKeepsItsOwnState(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	put := func(label, state, dest string) bool {
		t.Helper()
		ok, err := db.UpsertBinReturn(BinReturn{OrderUUID: "edge-two-bins", BinLabel: label, State: state, Destination: dest})
		testutil.MustNoErr(t, err, "upsert "+label+" "+state)
		return ok
	}
	if !put("BIN-B", protocol.BinReturnReturned, "SMN_001") {
		t.Fatal("BIN-B's returned was not written")
	}
	if !put("BIN-A", protocol.BinReturnReturning, "SMN_002") {
		t.Error("BIN-A's returning was refused: another bin's returned outranked it")
	}
	if put("BIN-B", protocol.BinReturnReturning, "SMN_003") {
		t.Error("a late returning overwrote BIN-B's returned")
	}

	got, err := db.BinReturnsForOrders([]string{"edge-two-bins"})
	testutil.MustNoErr(t, err, "read")
	var lines []string
	for _, r := range got["edge-two-bins"] {
		lines = append(lines, r.BinLabel+" "+r.State+" "+r.Destination)
	}
	if want := []string{"BIN-A returning SMN_002", "BIN-B returned SMN_001"}; !slices.Equal(lines, want) {
		t.Errorf("the order's notices = %q, want %q", lines, want)
	}
}
