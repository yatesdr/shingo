package service

import (
	"maps"
	"slices"
	"testing"

	"shingocore/store"
)

// TestV185_MovesReadTheCensusLists holds migration 185's move lists to the
// census's (uid_under_actor_census_test.go): the census is what found which
// writers put a station uid in actor, and the migration moves those rows.
// v185 moved every op, kind and key the census names today; it also moved the
// ones of writers deleted since (the delta applier's and the hold-drop
// record's), whose rows stand on disk, so it holds the census's lists, not
// equals them. A writer the census learns of that v185 did not move fails
// here.
func TestV185_MovesReadTheCensusLists(t *testing.T) {
	t.Parallel()
	for _, op := range UIDUnderActorLedgerOps {
		if !slices.Contains(store.V185LedgerUIDOps, op) {
			t.Errorf("the census names the ledger op %q, which v185 does not move (it moves %v)", op, store.V185LedgerUIDOps)
		}
	}
	for _, kind := range UIDUnderActorExceptionKinds {
		ops, ok := store.V185ExceptionUIDOps[kind]
		if !ok {
			t.Errorf("the census names the exception kind %q, which v185 does not move (it moves %v)", kind,
				slices.Sorted(maps.Keys(store.V185ExceptionUIDOps)))
			continue
		}
		want := UIDUnderActorExceptionOps[kind]
		if (ops == nil) != (want == nil) {
			t.Errorf("v185 moves kind %q on ops %v, the census names %v: any op and a list of ops disagree", kind, ops, want)
		}
		for _, op := range want {
			if !slices.Contains(ops, op) {
				t.Errorf("the census names kind %q on op %q, which v185 does not move (it moves %v)", kind, op, ops)
			}
		}
	}
	for kind, key := range UIDInExceptionDetail {
		if store.V185ExceptionDetailUID[kind] != key {
			t.Errorf("the census names the detail key %q of kind %q, which v185 does not move (it moves %v)", key, kind,
				store.V185ExceptionDetailUID)
		}
	}
	if got, want := slices.Sorted(slices.Values(store.V185LedgerActorStationOps)), slices.Sorted(slices.Values(ActorInLedgerStationOps)); !slices.Equal(got, want) {
		t.Errorf("v185 moves a Core actor out of station for the ops %v, the census names %v", got, want)
	}
}
