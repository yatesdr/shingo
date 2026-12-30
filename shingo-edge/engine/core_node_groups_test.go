package engine

import (
	"fmt"
	"reflect"
	"sort"
	"testing"

	"shingo/protocol"
	"shingoedge/domain"
)

// TestSetCoreNodes_RetainsGroupMembership: Core qualifies a group child as
// "Group.Child" and SetCoreNodes strips that to the bare name the runtime
// keys on. The membership is kept beside the map — it is what the cell
// picture's dock strip lists under "Supermarket Empty Totes" — and it is
// rebuilt on every sync, so a child that left its group leaves the list.
func TestSetCoreNodes_RetainsGroupMembership(t *testing.T) {
	t.Parallel()
	e := &Engine{Events: NewEventBus()}
	if got := e.CoreNodeGroups(); len(got) != 0 {
		t.Fatalf("a fresh engine knows groups: %v", got)
	}
	e.SetCoreNodes([]protocol.NodeInfo{
		{Name: "Supermarket Empty Totes", NodeType: protocol.NodeClassNGRP},
		{Name: "Supermarket Empty Totes.SMN_05", NodeType: "SMN"},
		{Name: "Supermarket Empty Totes.SMN_06", NodeType: "SMN"},
		{Name: "Supermarket Area.SMN_01", NodeType: "SMN"},
		{Name: "PLN_01", NodeType: "PLN"},
	}, false)
	groups := e.CoreNodeGroups()
	for _, m := range groups {
		sort.Strings(m)
	}
	want := map[string][]string{
		"Supermarket Empty Totes": {"SMN_05", "SMN_06"},
		"Supermarket Area":        {"SMN_01"},
	}
	if !reflect.DeepEqual(groups, want) {
		t.Errorf("groups = %v, want %v", groups, want)
	}
	// The bare names still key the node map, exactly as before.
	if _, ok := e.CoreNodes()["SMN_05"]; !ok {
		t.Error("SMN_05 lost its bare-name entry")
	}
	// A later sync without SMN_06 drops it from the group.
	e.SetCoreNodes([]protocol.NodeInfo{
		{Name: "Supermarket Empty Totes.SMN_05", NodeType: "SMN"},
	}, false)
	if got := e.CoreNodeGroups()["Supermarket Empty Totes"]; !reflect.DeepEqual(got, []string{"SMN_05"}) {
		t.Errorf("after a resync the group is %v, want [SMN_05] — membership is rebuilt, not accumulated", got)
	}
	// The copy handed out is a copy.
	e.CoreNodeGroups()["Supermarket Empty Totes"][0] = "MUTATED"
	if e.CoreNodeGroups()["Supermarket Empty Totes"][0] != "SMN_05" {
		t.Error("CoreNodeGroups handed out its own slice")
	}
}

// TestCoreNodeKinds_DerivedOncePerList: the node list's kinds are derived when
// the list arrives (SetCoreNodes) and handed out as they are, so a REQUEST that
// asks rule 6 whether a source is one spot copies no part of Core's list (the
// request path gains no copy). The answer is the one CoreNodeKindsOf
// gives for the list held, a later list replaces it, and a reader holding the
// earlier answer keeps its own.
//
// Not parallel: testing.AllocsPerRun refuses a parallel test.
func TestCoreNodeKinds_DerivedOncePerList(t *testing.T) {
	e := &Engine{Events: NewEventBus()}
	if !e.CoreNodeKinds().Empty() {
		t.Fatalf("a fresh engine's kinds are not empty: %+v", e.CoreNodeKinds())
	}
	e.SetCoreNodes([]protocol.NodeInfo{
		{Name: "MKT", NodeType: protocol.NodeClassNGRP, Kanban: true},
		{Name: "MKT.SMN_01", NodeType: "SMN"},
		{Name: "LANE_A", NodeType: protocol.NodeClassLANE},
		{Name: "PLN_01", NodeType: "PLN"},
	}, true)
	first := e.CoreNodeKinds()
	if want := domain.CoreNodeKindsOf(e.CoreNodes(), e.CoreNodeGroups(), true); !reflect.DeepEqual(first, want) {
		t.Fatalf("kinds = %+v\n  want %+v (CoreNodeKindsOf of the list held)", first, want)
	}
	if first.OneSpot("MKT") || first.OneSpot("LANE_A") || !first.OneSpot("PLN_01") || first.GroupOf("SMN_01") != "MKT" {
		t.Errorf("kinds read wrong: %+v", first)
	}
	// One read-lock round trip is the floor: a build with lock checking
	// allocates for it (lockcheck), a plain one does not.
	var plantWide bool
	floor := testing.AllocsPerRun(100, func() {
		e.coreNodesMu.RLock()
		plantWide = e.coreNodesPlantWide
		e.coreNodesMu.RUnlock()
	})
	_ = plantWide
	if n := testing.AllocsPerRun(100, func() { _ = e.CoreNodeKinds() }); n > floor {
		t.Errorf("CoreNodeKinds allocates %.0f times a call, a read lock alone %.0f; it must hand out the kinds "+
			"derived when the list arrived (SetCoreNodes), not rebuild them from copies of the list", n, floor)
	}
	e.SetCoreNodes([]protocol.NodeInfo{{Name: "PLN_02", NodeType: "PLN"}}, false)
	if got := e.CoreNodeKinds(); got.Known["PLN_01"] || !got.Known["PLN_02"] || got.PlantWide {
		t.Errorf("after a later list the kinds are %+v; want the later list's", got)
	}
	if !first.Known["PLN_01"] || first.Known["PLN_02"] {
		t.Errorf("a reader's earlier answer changed under it: %+v", first)
	}
}

// TestRecordKnownNodesOnly_ReadsTheListHeld: START's check that each position
// its record reads empty is a node Core knows, from the names derived when the
// list arrived. An empty list checks nothing; a name Core knows (bare, or the
// bare name of a group child kept qualified because two children collided)
// keeps its reading; an empty name Core does not know cannot answer. It runs
// under the line's lock, so its cost must not grow with Core's list: the same
// allocations for a list of 4 nodes and of 400.
//
// Not parallel: testing.AllocsPerRun refuses a parallel test.
func TestRecordKnownNodesOnly_ReadsTheListHeld(t *testing.T) {
	e := &Engine{Events: NewEventBus()}
	rec := map[string]binAnswer{"LINE": binThere, "SMN_01": binNone, "TYPO": binNone, "UNREAD": binUnanswered}
	if got := e.recordKnownNodesOnly(rec); !reflect.DeepEqual(got, rec) {
		t.Errorf("with no list heard the reading changed: %v", got)
	}
	small := []protocol.NodeInfo{{Name: "LINE"}, {Name: "G1.SMN_01"}, {Name: "G2.SMN_01"}, {Name: "PLN_01"}}
	e.SetCoreNodes(small, false)
	want := map[string]binAnswer{"LINE": binThere, "SMN_01": binNone, "TYPO": binUnanswered, "UNREAD": binUnanswered}
	if got := e.recordKnownNodesOnly(rec); !reflect.DeepEqual(got, want) {
		t.Errorf("reading = %v, want %v: a known empty name keeps its reading, an unknown one cannot answer", got, want)
	}
	known := map[string]binAnswer{"LINE": binThere, "SMN_01": binNone}
	cost := func() float64 {
		return testing.AllocsPerRun(50, func() { _ = e.recordKnownNodesOnly(known) })
	}
	few := cost()
	big := append([]protocol.NodeInfo(nil), small...)
	for i := 0; i < 396; i++ {
		big = append(big, protocol.NodeInfo{Name: fmt.Sprintf("N_%03d", i)})
	}
	e.SetCoreNodes(big, false)
	if many := cost(); many > few {
		t.Errorf("the check allocates %.0f times with 400 nodes and %.0f with 4: it copies Core's list per "+
			"REQUEST; read the names derived when the list arrived", many, few)
	}
}
