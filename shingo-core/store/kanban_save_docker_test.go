//go:build docker

package store_test

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
)

// kanban_save_docker_test.go — the one write: one audit row per changed field or
// list entry, none for what did not change, and all of it or none of it.

// kanbanAudit is a kanban's audit rows as "action old>new@actor", sorted.
func kanbanAudit(t *testing.T, db *store.DB, id int64) []string {
	t.Helper()
	rows, err := db.ListEntityAudit("node", id)
	testutil.MustNoErr(t, err, "audit")
	out := []string{}
	for _, r := range rows {
		out = append(out, fmt.Sprintf("%s %s>%s@%s", r.Action, r.OldValue, r.NewValue, r.Actor))
	}
	sort.Strings(out)
	return out
}

func TestSaveKanban_AuditsEachChangeOnce(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	k := testdb.MarkedGroup(t, db, "SK-K")
	spill, other := testdb.MarkedGroup(t, db, "SK-SPILL"), testdb.MarkedGroup(t, db, "SK-OTHER")
	press := &nodes.Node{Name: "SK-PRESS", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(press), "press")
	var small, big int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_types (code, totes_per_layer) VALUES ('SK-SMALL', 8) RETURNING id`).Scan(&small), "small")
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_types (code) VALUES ('SK-BIG') RETURNING id`).Scan(&big), "big")

	station, strict, want := "edge.1", true, 2
	family, err := db.EnsureCarrierFamily("SK-FAMILY")
	testutil.MustNoErr(t, err, "the family")
	wants := []store.KanbanLayerWant{{Layers: 0, Want: 1}, {Layers: 3, Want: 2}}
	first := store.KanbanChange{NodeID: *k, EnsureRow: true, StationUID: &station, Strict: &strict,
		Pools: map[int64]int{family: 5},
		Levels: []store.KanbanLevelChange{
			{BinTypeID: small, Want: &want, LayerWants: &wants},
			{BinTypeID: big, Want: &want},
		},
		Supports: &[]int64{press.ID},
		Sources:  &[]int64{*spill, *other},
	}
	testutil.MustNoErr(t, db.SaveKanban(first, "stephen"), "first save")
	wantRows := []string{
		"kanban:level:SK-BIG >2@stephen",
		"kanban:level:SK-SMALL >2@stephen",
		"kanban:layer_want:SK-SMALL:0 >1@stephen",
		"kanban:layer_want:SK-SMALL:3 >2@stephen",
		"kanban:pool:SK-FAMILY >5@stephen",
		"kanban:source:SK-OTHER >2@stephen",
		"kanban:source:SK-SPILL >1@stephen",
		"kanban:station >edge.1@stephen",
		"kanban:strict off>on@stephen",
		"kanban:support >SK-PRESS@stephen",
	}
	sort.Strings(wantRows)
	if got := kanbanAudit(t, db, *k); !reflect.DeepEqual(got, wantRows) {
		t.Errorf("first save's audit:\n got %v\nwant %v", got, wantRows)
	}

	// The same save again changes nothing and says nothing.
	testutil.MustNoErr(t, db.SaveKanban(first, "stephen"), "same save")
	if got := kanbanAudit(t, db, *k); len(got) != len(wantRows) {
		t.Errorf("a save that changed nothing wrote %d audit rows:\n%v", len(got)-len(wantRows), got)
	}

	// A list entry that moves, one that goes: a row each. The level's removal takes
	// its layer wants with it, each named.
	before := len(wantRows)
	testutil.MustNoErr(t, db.SaveKanban(store.KanbanChange{NodeID: *k,
		RemoveLevels: []int64{small},
		Supports:     &[]int64{},
		Sources:      &[]int64{*other},
	}, "ann"), "second save")
	got := kanbanAudit(t, db, *k)
	for _, row := range []string{
		"kanban:level:SK-SMALL 2>@ann",
		"kanban:layer_want:SK-SMALL:0 1>@ann",
		"kanban:layer_want:SK-SMALL:3 2>@ann",
		"kanban:support SK-PRESS>@ann",
		"kanban:source:SK-SPILL 1>@ann",
		"kanban:source:SK-OTHER 2>1@ann",
	} {
		if !contains(got, row) {
			t.Errorf("no audit row %q in %v", row, got)
		}
	}
	if len(got) != before+6 {
		t.Errorf("second save wrote %d rows, want 6: %v", len(got)-before, got)
	}
	sources, err := db.ListKanbanSources(*k)
	testutil.MustNoErr(t, err, "sources")
	if len(sources) != 1 || sources[0].SourceNodeID != *other || sources[0].Rank != 1 {
		t.Errorf("sources = %+v, want the survivor at rank 1", sources)
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// A save of several families' pools writes one row per family whose pool it changed, named by
// the family's code and reading the pool it replaced, and none for a pool it left as it was.
// The set, in any order.
func TestSaveKanban_APoolRowPerFamilyItChanged(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	k := testdb.MarkedGroup(t, db, "SKF-K")
	family := map[string]int64{}
	for _, code := range []string{"SKF-DELTA", "SKF-ALPHA", "SKF-ECHO", "SKF-CHARLIE", "SKF-BRAVO"} {
		id, err := db.EnsureCarrierFamily(code)
		testutil.MustNoErr(t, err, "family "+code)
		family[code] = id
	}
	testutil.MustNoErr(t, db.SaveKanban(store.KanbanChange{NodeID: *k, EnsureRow: true,
		Pools: map[int64]int{family["SKF-CHARLIE"]: 3, family["SKF-ECHO"]: 4}}, "stephen"), "first save")
	testutil.MustNoErr(t, db.SaveKanban(store.KanbanChange{NodeID: *k, Pools: map[int64]int{
		family["SKF-ECHO"]: 4, family["SKF-CHARLIE"]: 5, family["SKF-DELTA"]: 2, family["SKF-ALPHA"]: 6, family["SKF-BRAVO"]: 0,
	}}, "ann"), "second save")
	want := []string{
		"kanban:pool:SKF-ALPHA >6@ann",
		"kanban:pool:SKF-BRAVO >0@ann",
		"kanban:pool:SKF-CHARLIE 3>5@ann",
		"kanban:pool:SKF-CHARLIE >3@stephen",
		"kanban:pool:SKF-DELTA >2@ann",
		"kanban:pool:SKF-ECHO >4@stephen",
	}
	sort.Strings(want)
	if got := kanbanAudit(t, db, *k); !reflect.DeepEqual(got, want) {
		t.Errorf("the two saves' pool rows:\n got %v\nwant %v", got, want)
	}
}

// One save's pool rows are written in the families' code order, whatever order the change's
// map gives them: the code is the name each row carries, and the order the kanban's card lists
// its families in (store.kanbanMinimumsSQL, ORDER BY f.code). The families are made out of
// their codes' order, so their ids are not that order either: an id is a surrogate no plant
// reads, and two plants holding the same families number them differently.
func TestSaveKanban_PoolRowsComeInFamilyCodeOrder(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	k := testdb.MarkedGroup(t, db, "SKO-K")
	family := map[string]int64{}
	for _, code := range []string{"SKO-DELTA", "SKO-ALPHA", "SKO-ECHO", "SKO-CHARLIE", "SKO-BRAVO"} {
		id, err := db.EnsureCarrierFamily(code)
		testutil.MustNoErr(t, err, "family "+code)
		family[code] = id
	}
	testutil.MustNoErr(t, db.SaveKanban(store.KanbanChange{NodeID: *k, EnsureRow: true, Pools: map[int64]int{
		family["SKO-CHARLIE"]: 3, family["SKO-ALPHA"]: 1, family["SKO-ECHO"]: 5, family["SKO-BRAVO"]: 2, family["SKO-DELTA"]: 4,
	}}, "stephen"), "the save")
	rows, err := db.ListEntityAudit("node", *k)
	testutil.MustNoErr(t, err, "audit")
	got := []string{}
	for i := len(rows) - 1; i >= 0; i-- { // newest first: read back to the order written
		got = append(got, fmt.Sprintf("%s %s>%s", rows[i].Action, rows[i].OldValue, rows[i].NewValue))
	}
	want := []string{"kanban:pool:SKO-ALPHA >1", "kanban:pool:SKO-BRAVO >2", "kanban:pool:SKO-CHARLIE >3",
		"kanban:pool:SKO-DELTA >4", "kanban:pool:SKO-ECHO >5"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the save's pool rows, in the order written:\n got %v\nwant %v: write them in the families' code order (kanbanSave.applyPools)", got, want)
	}
}

// A plain group stays plain: its overflow is a property with the property's audit row. Its first
// row ends the property, with an audit row: a kanban has no overflow.
func TestSaveKanban_APlainGroupAndItsFirstRow(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.MarkedGroup(t, db, "SKP-SPILL")
	p := testdb.MarkedGroup(t, db, "SKP-PLAIN")

	name := "SKP-SPILL"
	testutil.MustNoErr(t, db.SaveKanban(store.KanbanChange{NodeID: *p, PlainOverflow: &name}, "stephen"), "plain overflow")
	if k, err := db.GetKanban(*p); err != nil || k != nil {
		t.Fatalf("a plain save made a row: %+v (%v)", k, err)
	}
	if got := db.GetNodeProperty(*p, nodes.PropOverflowDestination); got != name {
		t.Errorf("property = %q", got)
	}
	if got := kanbanAudit(t, db, *p); !reflect.DeepEqual(got, []string{"property:overflow_destination >SKP-SPILL@stephen"}) {
		t.Errorf("audit = %v", got)
	}
	target, err := db.OverflowTargetOf(*p)
	testutil.MustNoErr(t, err, "target")
	if target.Name != name {
		t.Errorf("target = %+v, want the property's name", target)
	}

	var bt int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_types (code) VALUES ('SKP-T') RETURNING id`).Scan(&bt), "bin type")
	want := 1
	testutil.MustNoErr(t, db.SaveKanban(store.KanbanChange{NodeID: *p, EnsureRow: true,
		Levels: []store.KanbanLevelChange{{BinTypeID: bt, Want: &want}}}, "stephen"), "first level")
	k, err := db.GetKanban(*p)
	testutil.MustNoErr(t, err, "kanban")
	if k == nil {
		t.Errorf("no row after the first level")
	}
	if got := kanbanAudit(t, db, *p); !contains(got, "property:overflow_destination SKP-SPILL>@stephen") {
		t.Errorf("audit = %v, want the property's end named", got)
	}
	if got := db.GetNodeProperty(*p, nodes.PropOverflowDestination); got != "" {
		t.Errorf("property = %q after the first row; a kanban has no overflow", got)
	}
	target, err = db.OverflowTargetOf(*p)
	testutil.MustNoErr(t, err, "target")
	if target.Name != "" {
		t.Errorf("target = %+v, want none: a kanban has no overflow", target)
	}

	dangling := testdb.MarkedGroup(t, db, "SKP-DANGLING")
	testutil.MustNoErr(t, db.SetNodeProperty(*dangling, nodes.PropOverflowDestination, "SKP-NOWHERE"), "dangling")
	testutil.MustNoErr(t, db.SaveKanban(store.KanbanChange{NodeID: *dangling, EnsureRow: true}, "stephen"), "row")
	if got := db.GetNodeProperty(*dangling, nodes.PropOverflowDestination); got != "" {
		t.Errorf("property = %q", got)
	}
}

// All of it or none of it: a save that fails part way leaves every row and every
// audit row as they were. The failing part here is a foreign key:
// a source that does not exist.
func TestSaveKanban_OneTransaction(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	k := testdb.MarkedGroup(t, db, "SKT-K")
	station := "edge.1"
	err := db.SaveKanban(store.KanbanChange{NodeID: *k, EnsureRow: true, StationUID: &station,
		Sources: &[]int64{999999999}}, "stephen")
	if err == nil || !strings.Contains(err.Error(), "source") {
		t.Fatalf("save of a source that does not exist: %v", err)
	}
	if row, err := db.GetKanban(*k); err != nil || row != nil {
		t.Errorf("the failed save left a row: %+v (%v)", row, err)
	}
	if got := kanbanAudit(t, db, *k); len(got) != 0 {
		t.Errorf("the failed save left audit rows: %v", got)
	}
}

// TestSaveKanban_AStaleSaveWritesNothing: a save carrying the supports its saver loaded is
// made only while they are what is stored, as a set: order and repeats aside. One made over a
// read gone stale writes nothing, not even its parts that leave the supports alone.
func TestSaveKanban_AStaleSaveWritesNothing(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	k := testdb.MarkedGroup(t, db, "SKS-K")
	a, b := &nodes.Node{Name: "SKS-A", Enabled: true}, &nodes.Node{Name: "SKS-B", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(a), "a")
	testutil.MustNoErr(t, db.CreateNode(b), "b")
	var typ int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_types (code) VALUES ('SKS-T') RETURNING id`).Scan(&typ), "type")
	one, two := 1, 2
	testutil.MustNoErr(t, db.SaveKanban(store.KanbanChange{NodeID: *k, EnsureRow: true,
		Levels:   []store.KanbanLevelChange{{BinTypeID: typ, Want: &one}},
		Supports: &[]int64{a.ID, b.ID}}, "test"), "the kanban")
	audit := kanbanAudit(t, db, *k)
	want := func(label string, n int) {
		t.Helper()
		levels, err := db.ListKanbanLevels(*k)
		testutil.MustNoErr(t, err, "levels")
		if len(levels) != 1 || levels[0].Want != n {
			t.Errorf("%s: levels = %+v, want one at %d", label, levels, n)
		}
	}

	stale := store.KanbanChange{NodeID: *k, WasSupports: &[]int64{a.ID},
		Levels: []store.KanbanLevelChange{{BinTypeID: typ, Want: &two}}}
	if err := db.SaveKanban(stale, "test"); !errors.Is(err, store.ErrKanbanChanged) {
		t.Fatalf("a save over a read of one of two supports: err = %v, want ErrKanbanChanged", err)
	}
	want("after the stale save", 1)
	if got := kanbanAudit(t, db, *k); !reflect.DeepEqual(got, audit) {
		t.Errorf("the stale save wrote audit rows: %v, was %v", got, audit)
	}

	fresh := stale
	fresh.WasSupports = &[]int64{b.ID, a.ID, b.ID}
	testutil.MustNoErr(t, db.SaveKanban(fresh, "test"), "a save over the stored set, in another order")
	want("after the fresh save", 2)
}
