//go:build docker

package bins_test

import (
	"database/sql"
	"errors"
	"shingocore/store/reservations"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
)

// fence_test.go: the rules that hide a carrier from a plant-wide empty search
// (FencedNodesCTE), at the query. A carrier is hidden when its node sits under a
// kanban G and (i) G is strict and does not support the asker, the fence; or
// (ii) G is the group a keeper's top-off exists to fill. Two rules, not one: the
// fence asks "are you an outsider here?" (a keeper is not, at its own group),
// rule (ii) asks "are you filling this group?". The keeper is exempt from (i)
// at its own group and caught by (ii) there anyway; a supported press reaches
// its own group through the supports list.

// fenceFixture builds a kanban holding one empty carrier of `code`, plus an
// identical carrier OUTSIDE it, and returns the two bin ids. The outside carrier
// makes each assertion discriminate: with the fenced carrier alone, a broken
// query would pass by returning nothing for the wrong reason.
func fenceFixture(t *testing.T, db *store.DB, prefix, code string, strict bool) (grpID, inside, outside int64) {
	t.Helper()
	sdb := db.DB

	grpID, err := nodes.CreateGroup(sdb, prefix+"-GRP")
	testutil.MustNoErr(t, err, "CreateGroup")
	testdb.MarkGroup(t, db, grpID)
	// UPSERT, because the reciprocity case builds TWO groups holding the SAME
	// carrier type — which is the whole shape it is testing, not an accident of
	// the fixture.
	var btID int64
	testutil.MustNoErr(t, sdb.QueryRow(`
		INSERT INTO bin_types (code) VALUES ($1)
		ON CONFLICT (code) DO UPDATE SET code = EXCLUDED.code
		RETURNING id`, code).Scan(&btID), "bin type")

	slot := &nodes.Node{Name: prefix + "-POS", Enabled: true, ParentID: &grpID}
	testutil.MustNoErr(t, nodes.Create(sdb, slot), "create position")
	testutil.MustNoErr(t, sdb.QueryRow(
		`INSERT INTO bins (bin_type_id, label, node_id, status) VALUES ($1,$2,$3,'available') RETURNING id`,
		btID, prefix+"-INSIDE", slot.ID).Scan(&inside), "inside carrier")

	// In a plain group of its own: a flat position at depth 1, as the inside
	// one is, so the two tie on depth and the bin id decides. A loose node
	// (no depth) would rank first (TestFindEmptyOfType_ALooseNodeAheadOfAGroupSlot).
	elsewhere, err := nodes.CreateGroup(sdb, prefix+"-ELSEWHERE")
	testutil.MustNoErr(t, err, "CreateGroup elsewhere")
	far := &nodes.Node{Name: prefix + "-FAR", Enabled: true, ParentID: &elsewhere}
	testutil.MustNoErr(t, nodes.Create(sdb, far), "create outside node")
	testutil.MustNoErr(t, sdb.QueryRow(
		`INSERT INTO bins (bin_type_id, label, node_id, status) VALUES ($1,$2,$3,'available') RETURNING id`,
		btID, prefix+"-OUTSIDE", far.ID).Scan(&outside), "outside carrier")

	if strict {
		testdb.KanbanStrict(t, db, grpID, true)
	}
	// The inside carrier has the LOWER id, so an unfenced search prefers it and
	// every assertion below discriminates.
	if inside >= outside {
		t.Fatalf("fixture: inside id %d does not precede outside %d", inside, outside)
	}
	return grpID, inside, outside
}

// supportProcess registers a process node as supported by the group.
func supportProcess(t *testing.T, db *store.DB, grpID int64, name string) {
	t.Helper()
	p := &nodes.Node{Name: name, Enabled: true}
	testutil.MustNoErr(t, nodes.Create(db.DB, p), "create process node")
	testutil.MustNoErr(t, nodes.SetKanbanSupports(db.DB, grpID, []int64{p.ID}), "set supports")
}

// ── The default: SHARING ────────────────────────────────────────────────────

// TestFence_SharingIsTheDefault: a zero fence fences nothing, and a group that
// is not strict fences nothing either, for an asker with a process or an ask
// naming none. Plant-wide sharing is the default everywhere, to keep lines
// running; the fenced zones are the strict kanbans.
func TestFence_SharingIsTheDefault(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, inside, _ := fenceFixture(t, db, "SHARE", "SHARE-45x58", false)

	for _, tc := range []struct {
		name  string
		fence bins.EmptyFence
	}{
		{"no fence at all", bins.EmptyFence{}},
		{"an asker with a process, group NOT strict", bins.EmptyFence{ProcessNode: "SHARE-OUTSIDER"}},
		{"an ask that names no press, group NOT strict", bins.EmptyFence{Asking: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := bins.FindEmptyOfType(db.DB, "SHARE-45x58", "", 0, tc.fence, reservations.Anyone, domain.Height{})
			testutil.MustNoErr(t, err, "find")
			if got == nil || got.ID != inside {
				t.Errorf("got %v, want the group's carrier %d. Sharing is the plant default; "+
					"a group nobody fenced is not a fence", got, inside)
			}
		})
	}
}

// ── Rule (i): the fence ─────────────────────────────────────────────────────

func TestFence_StrictGroupHidesFromOutsidersAndNotFromSupported(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	grpID, inside, outside := fenceFixture(t, db, "STRICT", "STRICT-45x58", true)
	supportProcess(t, db, grpID, "STRICT-PRESS-1")

	t.Run("an outsider cannot see it", func(t *testing.T) {
		got, err := bins.FindEmptyOfType(db.DB, "STRICT-45x58", "", 0,
			bins.EmptyFence{ProcessNode: "STRICT-SOMEONE-ELSE"}, reservations.Anyone, domain.Height{})
		testutil.MustNoErr(t, err, "find")
		if got == nil || got.ID != outside {
			t.Errorf("got %v, want the carrier OUTSIDE the fence (%d). A strict group's "+
				"empties are reserved for the processes it supports — an outsider's "+
				"plant-wide scan must not see them", got, outside)
		}
	})

	t.Run("a supported press can", func(t *testing.T) {
		got, err := bins.FindEmptyOfType(db.DB, "STRICT-45x58", "", 0,
			bins.EmptyFence{ProcessNode: "STRICT-PRESS-1"}, reservations.Anyone, domain.Height{})
		testutil.MustNoErr(t, err, "find")
		if got == nil || got.ID != inside {
			t.Errorf("got %v, want the group's own carrier %d. Dedication binds OUTSIDERS, "+
				"not the press the group exists to serve", got, inside)
		}
	})

	t.Run("a nameless asker is an outsider", func(t *testing.T) {
		// Blank ProcessNode means "supported nowhere", which is the safe reading
		// of an ask that names no process.
		got, err := bins.FindEmptyOfType(db.DB, "STRICT-45x58", "", 0,
			bins.EmptyFence{OriginGroup: "STRICT-NOT-THIS-GROUP"}, reservations.Anyone, domain.Height{})
		testutil.MustNoErr(t, err, "find")
		if got == nil || got.ID != outside {
			t.Errorf("got %v, want %d — an ask naming no process cannot be supported "+
				"anywhere, and the safe reading of that is 'not for you'", got, outside)
		}
	})

	t.Run("an ask that names no press is an outsider", func(t *testing.T) {
		// An order's ask with no press and no group to fill (a loader's, a
		// person's): the answer it gets when it names the group.
		got, err := bins.FindEmptyOfType(db.DB, "STRICT-45x58", "", 0,
			bins.EmptyFence{Asking: true}, reservations.Anyone, domain.Height{})
		testutil.MustNoErr(t, err, "find")
		if got == nil || got.ID != outside {
			t.Errorf("got %v, want %d — an ask naming no press is supported nowhere, "+
				"on the plant-wide scan as at the group it names", got, outside)
		}
	})

	t.Run("a read with no order in hand sees it", func(t *testing.T) {
		got, err := bins.FindEmptyOfType(db.DB, "STRICT-45x58", "", 0,
			bins.EmptyFence{}, reservations.Anyone, domain.Height{})
		testutil.MustNoErr(t, err, "find")
		if got == nil || got.ID != inside {
			t.Errorf("got %v, want the group's carrier %d — the zero fence is no ask, and "+
				"fences nothing", got, inside)
		}
	})
}

// TestFence_TheKeepersTopOffIsUnchangedByTheAsk: a keeper's top-off names no
// process and its fence is rendered by the group it fills (OriginGroup), so
// marking it an ask changes nothing it finds. At a strict group it fills it is
// caught by rule (ii); at another strict group it is an outsider; it reaches
// outside both.
func TestFence_TheKeepersTopOffIsUnchangedByTheAsk(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	grpID, inside, outside := fenceFixture(t, db, "KTOP", "KTOP-45x58", true)
	supportProcess(t, db, grpID, "KTOP-PRESS")
	for _, filling := range []string{"KTOP-GRP", "KTOP-ANOTHER-GRP"} {
		for _, asking := range []bool{false, true} {
			got, err := bins.FindEmptyOfType(db.DB, "KTOP-45x58", "", 0,
				bins.EmptyFence{OriginGroup: filling, Asking: asking}, reservations.Anyone, domain.Height{})
			testutil.MustNoErr(t, err, "find")
			if got == nil || got.ID != outside {
				t.Errorf("a keeper filling %s (asking %v) got %v, want %d outside the strict group (%d inside)",
					filling, asking, got, outside, inside)
			}
		}
	}
}

// TestFence_StrictWithNoSupportsFencesEveryone: a strict group that supports
// nobody fences everybody, which is right rather than degenerate: it is a group
// in the middle of being configured.
func TestFence_StrictWithNoSupportsFencesEveryone(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, _, outside := fenceFixture(t, db, "NOSUP", "NOSUP-45x58", true)

	got, err := bins.FindEmptyOfType(db.DB, "NOSUP-45x58", "", 0,
		bins.EmptyFence{ProcessNode: "NOSUP-ANYONE"}, reservations.Anyone, domain.Height{})
	testutil.MustNoErr(t, err, "find")
	if got == nil || got.ID != outside {
		t.Errorf("got %v, want %d. 'I have not said who this is for' reads as 'not for "+
			"you' — the alternative is a half-configured fence that leaks", got, outside)
	}
}

// ── Rule (ii): not from the group being filled ──────────────────────────────

// TestFence_KeeperNeverSourcesFromTheGroupItIsFilling: a top-off ask does not
// source from the group it is filling, strict or not.
//
// Scar: a six-position group standing at 2 of a level of 4 dispatched both its
// top-off asks against its own carriers, moving them between its positions; the
// claims dropped `resident`, which reopened the gap, which asked again, and the
// group shuffled itself and never reached its level.
func TestFence_KeeperNeverSourcesFromTheGroupItIsFilling(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, inside, outside := fenceFixture(t, db, "SELF", "SELF-45x58", false)

	// NOT STRICT, deliberately. Filling a group from itself is a null trip
	// whether or not anybody has fenced it, so rule (ii) does not consult
	// strict.
	got, err := bins.FindEmptyOfType(db.DB, "SELF-45x58", "", 0,
		bins.EmptyFence{OriginGroup: "SELF-GRP"}, reservations.Anyone, domain.Height{})
	testutil.MustNoErr(t, err, "find")
	if got == nil || got.ID != outside {
		t.Errorf("got %v, want the carrier outside the group (%d). Sourcing from the group "+
			"being filled moves a carrier from one of its positions to another and claims "+
			"it on the way, which drops the count that decides whether to ask again",
			got, outside)
	}
	_ = inside
}

// TestFence_ExcludesTheGroupAndNothingElse: with the fenced carrier the only
// one left, an outsider's search finds none and says so with sql.ErrNoRows, the
// family's none-found, where a fence CTE is exactly where a broken query would
// hide; the other cases' outside carrier shows the rest of the plant stays
// reachable.
func TestFence_ExcludesTheGroupAndNothingElse(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, inside, outside := fenceFixture(t, db, "NARROW", "NARROW-45x58", true)

	// Remove the outside candidate: now the ONLY carrier is the fenced one, and
	// the honest answer is none-found rather than a carrier from the fence.
	_, err := db.Exec(`DELETE FROM bins WHERE id = $1`, outside)
	testutil.MustNoErr(t, err, "remove the outside carrier")

	got, ferr := bins.FindEmptyOfType(db.DB, "NARROW-45x58", "", 0,
		bins.EmptyFence{ProcessNode: "NARROW-OUTSIDER"}, reservations.Anyone, domain.Height{})
	if got != nil {
		t.Fatalf("returned carrier %d from inside the fence (%d)", got.ID, inside)
	}
	if !errors.Is(ferr, sql.ErrNoRows) {
		t.Errorf("err = %v, want sql.ErrNoRows. A fenced-out search that ran and matched "+
			"nothing must say so in the family's language — MG3-1a's rule applies to the "+
			"new query too, and a fence CTE is exactly where a broken one would hide", ferr)
	}
}

// ── Reciprocity, and nesting ────────────────────────────────────────────────

// TestFence_ReciprocityFallsOutOfTheSameRule: two strict kanbans cannot drain
// each other, with nothing written to arrange it: a keeper topping up A is not
// in B's supports either, so it is an outsider at B by the rule that makes a
// press an outsider at A.
func TestFence_ReciprocityFallsOutOfTheSameRule(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, aInside, aOutside := fenceFixture(t, db, "RECIP-A", "RECIP-45x58", true)
	_, bInside, bOutside := fenceFixture(t, db, "RECIP-B", "RECIP-45x58", true)

	// THE UNFENCED CARRIERS GO. fenceFixture lands one outside each group so the
	// other cases can discriminate "took the fenced one" from "found nothing";
	// here they would answer the question for the wrong reason, because a
	// carrier standing in no group at all is sourceable by everybody and proves
	// nothing about reciprocity.
	_, err := db.Exec(`DELETE FROM bins WHERE id IN ($1, $2)`, aOutside, bOutside)
	testutil.MustNoErr(t, err, "remove the unfenced carriers")

	// A keeper filling A, looking for a carrier. B is strict and does not
	// support it; A is its own group. Both are closed to it.
	got, err := bins.FindEmptyOfType(db.DB, "RECIP-45x58", "", 0,
		bins.EmptyFence{OriginGroup: "RECIP-A-GRP"}, reservations.Anyone, domain.Height{})
	if got != nil {
		t.Errorf("got carrier %d (A holds %d, B holds %d). A keeper must reach neither its "+
			"own group nor another kanban — the market and the cells are where it "+
			"sources", got.ID, aInside, bInside)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("err = %v, want sql.ErrNoRows", err)
	}
}

// TestFence_ClosesNesting: a carrier in a group inside a fenced group is
// fenced, because the exclusion is a descendant walk from the fenced roots, not
// a check of the group's direct children.
func TestFence_ClosesNesting(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sdb := db.DB
	grpID, _, outside := fenceFixture(t, db, "NEST", "NEST-45x58", true)

	// A group inside the fenced group, with a carrier in it.
	innerID, err := nodes.CreateGroup(sdb, "NEST-INNER")
	testutil.MustNoErr(t, err, "inner group")
	testdb.MarkGroup(t, db, innerID)
	_, err = sdb.Exec(`UPDATE nodes SET parent_id = $1 WHERE id = $2`, grpID, innerID)
	testutil.MustNoErr(t, err, "nest the inner group")

	var btID int64
	testutil.MustNoErr(t, sdb.QueryRow(
		`SELECT id FROM bin_types WHERE code = 'NEST-45x58'`).Scan(&btID), "bin type")
	innerSlot := &nodes.Node{Name: "NEST-INNER-POS", Enabled: true, ParentID: &innerID}
	testutil.MustNoErr(t, nodes.Create(sdb, innerSlot), "inner position")
	var nested int64
	testutil.MustNoErr(t, sdb.QueryRow(
		`INSERT INTO bins (bin_type_id, label, node_id, status) VALUES ($1,'NEST-NESTED',$2,'available') RETURNING id`,
		btID, innerSlot.ID).Scan(&nested), "nested carrier")

	// Remove the group's own direct carrier, so the NESTED one is the only thing
	// the fence could leak.
	_, err = sdb.Exec(`DELETE FROM bins WHERE label = 'NEST-INSIDE'`)
	testutil.MustNoErr(t, err, "remove the direct carrier")

	got, ferr := bins.FindEmptyOfType(sdb, "NEST-45x58", "", 0,
		bins.EmptyFence{ProcessNode: "NEST-OUTSIDER"}, reservations.Anyone, domain.Height{})
	testutil.MustNoErr(t, ferr, "find")
	if got == nil || got.ID != outside {
		t.Errorf("got %v, want the carrier outside the fence (%d) — the nested carrier %d "+
			"leaked. Membership is in ANY kanban ancestor, which is what a descendant "+
			"walk from the fenced roots answers and what a direct-children check does not",
			got, outside, nested)
	}
}

// ── The count stays physical ────────────────────────────────────────────────

// TestFence_CountIsUnfenced: no fence enters a count, and the count takes no
// fence argument. A count that hid a fenced carrier would report the group
// short of carriers standing in it, and the keeper would order more, an
// overfill nothing cancels; and the level would depend on who is asking, which
// is no property a level has.
func TestFence_CountIsUnfenced(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	grpID, _, _ := fenceFixture(t, db, "PHYS", "PHYS-45x58", true)

	n, err := bins.CountEmptyOfTypeInGroup(db.DB, "PHYS-45x58", grpID, domain.Height{})
	testutil.MustNoErr(t, err, "count")
	if n != 1 {
		t.Errorf("count = %d, want 1. The level is PHYSICAL: how many carriers are standing "+
			"there, not how many some particular asker is allowed to take", n)
	}
}

// TestFence_AnAbovePoolCartInALane: a keeper's top-off at a kanban with supports, a cart of its
// family standing above its pool of 0. On the kanban's own position or in a slot of its lane,
// the cart is nobody's: the top-off takes it first, and the forecast counts it. With two
// carts, one in each, over a pool of 1, the forecast counts the one above the pool, not one
// per place.
func TestFence_AnAbovePoolCartInALane(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sdb := db.DB
	grpID, inside, outside := fenceFixture(t, db, "ALP", "ALP-45x58", false)
	supportProcess(t, db, grpID, "ALP-PRESS")
	_, err := sdb.Exec(`INSERT INTO kanban_families (kanban_node_id, family_id, pool)
		SELECT $1, family_id, 0 FROM bin_types WHERE code = 'ALP-45x58'`, grpID)
	testutil.MustNoErr(t, err, "a pool of 0")
	lane, err := nodes.AddLane(sdb, grpID, "ALP-LANE")
	testutil.MustNoErr(t, err, "lane")
	depth := 1
	slot := &nodes.Node{Name: "ALP-LANE-S1", Enabled: true, ParentID: &lane, Depth: &depth}
	testutil.MustNoErr(t, nodes.Create(sdb, slot), "lane slot")
	fence := bins.EmptyFence{OriginGroup: "ALP-ANOTHER-GRP"}
	forecast := func() int {
		t.Helper()
		counts, err := bins.SourceableCounts(sdb, []string{"ALP-45x58"}, fence)
		testutil.MustNoErr(t, err, "forecast")
		return counts["ALP-45x58"]
	}

	for _, at := range []string{"ALP-POS", "ALP-LANE-S1"} {
		_, err := sdb.Exec(`UPDATE bins SET node_id = (SELECT id FROM nodes WHERE name = $1) WHERE id = $2`, at, inside)
		testutil.MustNoErr(t, err, "stand the cart")
		got, err := bins.FindEmptyOfType(sdb, "ALP-45x58", "", 0, fence, reservations.Anyone, domain.Height{})
		testutil.MustNoErr(t, err, "find")
		if got == nil || got.ID != inside {
			t.Errorf("on %s: the top-off got %v, want the cart above the pool %d (outside: %d)", at, got, inside, outside)
		}
		if n := forecast(); n != 2 {
			t.Errorf("on %s: the forecast = %d, want 2: the cart above the pool and the one outside", at, n)
		}
	}

	_, err = sdb.Exec(`INSERT INTO bins (bin_type_id, label, node_id, status)
		SELECT bin_type_id, 'ALP-SECOND', (SELECT id FROM nodes WHERE name = 'ALP-POS'), 'available' FROM bins WHERE id = $1`, inside)
	testutil.MustNoErr(t, err, "a second cart on the position")
	_, err = sdb.Exec(`UPDATE kanban_families SET pool = 1 WHERE kanban_node_id = $1`, grpID)
	testutil.MustNoErr(t, err, "a pool of 1")
	if n := forecast(); n != 2 {
		t.Errorf("two carts over a pool of 1, one on the position and one in the lane: the forecast = %d, "+
			"want 2: the one above the pool and the one outside", n)
	}
}
