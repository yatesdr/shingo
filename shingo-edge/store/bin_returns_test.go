package store

import (
	"slices"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// TestBinReturnSupersedes pins the precedence rule as a table: returned and
// held are final, a late returning never overwrites either, held never
// overwrites returned, returned overwrites held, and an unknown state never
// wins.
func TestBinReturnSupersedes(t *testing.T) {
	t.Parallel()
	const (
		ing = protocol.BinReturnReturning
		ed  = protocol.BinReturnReturned
		hd  = protocol.BinReturnHeld
	)
	cases := []struct {
		stored, incoming string
		want             bool
	}{
		{"", ing, true},
		{"", ed, true},
		{"", hd, true},
		{ing, ing, true},
		{ing, ed, true},
		{ing, hd, true},
		{ed, ing, false},
		{hd, ing, false},
		{ed, hd, false},
		{hd, ed, true},
		{ed, ed, true},
		{hd, hd, true},
		{ing, "bogus", false},
		{"", "", false},
	}
	for _, c := range cases {
		if got := BinReturnSupersedes(c.stored, c.incoming); got != c.want {
			t.Errorf("BinReturnSupersedes(%q, %q) = %v, want %v", c.stored, c.incoming, got, c.want)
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
