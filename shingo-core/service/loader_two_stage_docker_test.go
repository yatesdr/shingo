//go:build docker

package service

import (
	"errors"
	"shingocore/internal/testdb"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
)

// loader_two_stage_docker_test.go — a two-stage unloader set up as one: both
// stages and the link, with where stage 1 sends a cart derived from stage 2.

type twoStageFixture struct {
	db      *store.DB
	loader  *LoaderService
	carrier *bins.BinType
	stage2  *nodes.Node
	out     *nodes.Node
}

func newTwoStageFixture(t *testing.T) twoStageFixture {
	t.Helper()
	db := testDB(t)
	f := twoStageFixture{
		db:      db,
		loader:  NewLoaderService(db, nil),
		carrier: &bins.BinType{Code: "TS-CART", RequiredRobotGroup: "CART-BOTS"},
		stage2:  &nodes.Node{Name: "TS-S2-A", Enabled: true},
		out:     &nodes.Node{Name: "TS-EMPTIES", Enabled: true},
	}
	testutil.MustNoErr(t, db.CreateBinType(f.carrier), "create carrier type")
	testutil.MustNoErr(t, db.CreateNode(f.stage2), "create stage-2 node")
	testutil.MustNoErr(t, db.CreateNode(f.out), "create empties node")
	return f
}

func (f twoStageFixture) create(t *testing.T, name string) (int64, int64) {
	t.Helper()
	s1, s2, err := f.loader.CreateTwoStage(TwoStageCreate{Name: name, AcceptPartials: true, AutoPush: true})
	testutil.MustNoErr(t, err, "create two-stage")
	return s1, s2
}

func TestCreateTwoStage_LinksStagesWithNoPlacement(t *testing.T) {
	t.Parallel()
	f := newTwoStageFixture(t)
	s1, s2 := f.create(t, "TS-UNLOADER")

	one, err := f.db.GetLoader(s1)
	testutil.MustNoErr(t, err, "read stage 1")
	if one.Role != loaders.RoleConsume || one.SecondStageLoaderID == nil || *one.SecondStageLoaderID != s2 {
		t.Errorf("stage 1 = role %s link %v, want an unloader naming stage 2 %d", one.Role, one.SecondStageLoaderID, s2)
	}
	if one.OutboundDest != "" || !one.AcceptPartials || !one.AutoPush {
		t.Errorf("stage 1 = out %q partials %v push %v, want nowhere yet, true, true",
			one.OutboundDest, one.AcceptPartials, one.AutoPush)
	}
	two, err := f.db.GetLoader(s2)
	testutil.MustNoErr(t, err, "read stage 2")
	// Stage 1 takes a bin off (consume); stage 2 puts one on (produce).
	if two.Role != loaders.RoleProduce || two.SecondStageLoaderID != nil || two.OutboundDest != "" || two.InboundSource != "" {
		t.Errorf("stage 2 = %+v, want a produce loader with nothing placed", two)
	}
	if _, _, err := f.loader.CreateTwoStage(TwoStageCreate{}); err == nil {
		t.Error("a pair with no name was created")
	}
	// Each stage's group is made with the pair, empty, known by its row.
	for _, st := range []*loaders.Loader{one, two} {
		want := map[int64]string{s1: "TS-UNLOADER · stage 1", s2: "TS-UNLOADER · stage 2"}[st.ID]
		if st.GroupNodeID == nil {
			t.Errorf("%s has no group at its create, want %s", st.Name, want)
			continue
		}
		g, err := f.db.GetNode(*st.GroupNodeID)
		testutil.MustNoErr(t, err, "read the stage's group")
		if g.Name != want || !g.IsSynthetic {
			t.Errorf("%s's group = %s (synthetic %v), want %s", st.Name, g.Name, g.IsSynthetic, want)
		}
	}
	if _, _, err := f.loader.CreateTwoStage(TwoStageCreate{Name: "TS-UNLOADER"}); !errors.Is(err, ErrGroupNameTaken) {
		t.Errorf("a second pair under the same name: err = %v, want ErrGroupNameTaken: a stage's group takes no suffix", err)
	}
}

// Direct mode: stage 1 sends to stage 2's group, the group Core made with the
// pair, with one window as with several (owner, Q4 of the eighth answers: no
// exemption); a window standing in another group is refused, naming the group
// and saying what to do. A window taken off leaves the group and the group
// stays: groups go with their loader, not with its windows.
func TestTwoStage_DirectModeDerivesStage1Destination(t *testing.T) {
	t.Parallel()
	f := newTwoStageFixture(t)
	s1, s2 := f.create(t, "TS-DIRECT")
	testutil.MustNoErr(t, f.loader.SetHome(s2, f.stage2.ID, "", "", 0), "stage-2 window")
	one, err := f.db.GetLoader(s1)
	testutil.MustNoErr(t, err, "read stage 1")
	grp, err := f.db.GetNodeByDotName(one.OutboundDest)
	if err != nil || grp == nil || !grp.IsSynthetic || grp.Name != "TS-DIRECT · stage 2" {
		t.Fatalf("stage 1 sends to %q with one window, want stage 2's group TS-DIRECT · stage 2", one.OutboundDest)
	}
	if n, err := f.db.GetNode(f.stage2.ID); err != nil || n.ParentID == nil || *n.ParentID != grp.ID {
		t.Errorf("the one stage-2 window stands outside stage 2's group (err %v)", err)
	}

	grpID, err := f.db.CreateNodeGroup("TS-SOMEONE-ELSES")
	testutil.MustNoErr(t, err, "other group")
	testdb.MarkGroup(t, f.db, grpID)
	taken := &nodes.Node{Name: "TS-TAKEN", Enabled: true, ParentID: &grpID}
	testutil.MustNoErr(t, f.db.CreateNode(taken), "node in another group")
	err = f.loader.SetHome(s2, taken.ID, "", "", 0)
	if !errors.Is(err, ErrWindowInAnotherGroup) || !strings.Contains(err.Error(), "TS-SOMEONE-ELSES") ||
		!strings.Contains(err.Error(), "then add it again") {
		t.Errorf("window in another group: err = %v, want ErrWindowInAnotherGroup naming TS-SOMEONE-ELSES and what to do", err)
	}

	// Two windows then one: the group stays, and stage 1 still sends into it.
	second := &nodes.Node{Name: "TS-S2-B", Enabled: true}
	testutil.MustNoErr(t, f.db.CreateNode(second), "second window")
	testutil.MustNoErr(t, f.loader.SetHome(s2, second.ID, "", "", 0), "second stage-2 window")
	testutil.MustNoErr(t, f.loader.RemoveHome(s2, second.ID), "remove a window")
	one, err = f.db.GetLoader(s1)
	testutil.MustNoErr(t, err, "read stage 1")
	if one.OutboundDest != grp.Name {
		t.Errorf("back to one window, stage 1 sends to %q, want stage 2's group %s", one.OutboundDest, grp.Name)
	}
	if n, err := f.db.GetNode(second.ID); err != nil || n.ParentID != nil {
		t.Errorf("the window taken off still stands in a group (err %v)", err)
	}
	if n, err := f.db.GetNode(f.stage2.ID); err != nil || n.ParentID == nil || *n.ParentID != grp.ID {
		t.Errorf("the window kept left stage 2's group (err %v)", err)
	}
	testutil.MustNoErr(t, f.loader.RemoveHome(s2, f.stage2.ID), "remove the last window")
	one, err = f.db.GetLoader(s1)
	testutil.MustNoErr(t, err, "read stage 1")
	if one.OutboundDest != "" {
		t.Errorf("with no window, stage 1 sends to %q, want nowhere: the CLEAR refuses", one.OutboundDest)
	}
	if g, err := f.db.GetNode(grp.ID); err != nil || g == nil {
		t.Errorf("stage 2's group went with its last window (err %v), want it kept with its loader", err)
	}
}

// Pull mode: stage 2 names a wait group, and stage 1 sends there — whatever a
// stage-1 update says.
func TestTwoStage_PullModeSendsStage1ToTheWaitGroup(t *testing.T) {
	t.Parallel()
	f := newTwoStageFixture(t)
	s1, s2 := f.create(t, "TS-PULL")
	grpID, err := f.db.CreateNodeGroup("TS-WAIT")
	testutil.MustNoErr(t, err, "wait group")
	testdb.MarkGroup(t, f.db, grpID)
	testutil.MustNoErr(t, f.loader.SetHome(s2, f.stage2.ID, "", "", 0), "stage-2 window")
	two, err := f.db.GetLoader(s2)
	testutil.MustNoErr(t, err, "read stage 2")
	testutil.MustNoErr(t, f.loader.Update(LoaderUpdate{ID: s2, Name: two.Name, InboundSource: "TS-WAIT"}), "pull from the wait group")
	one, err := f.db.GetLoader(s1)
	testutil.MustNoErr(t, err, "read stage 1")
	if one.OutboundDest != "TS-WAIT" {
		t.Errorf("stage 1 sends to %q, want the wait group TS-WAIT", one.OutboundDest)
	}
	testutil.MustNoErr(t, f.loader.Update(LoaderUpdate{ID: s1, Name: one.Name, OutboundDest: f.out.Name,
		AcceptPartials: one.AcceptPartials, AutoPush: one.AutoPush}), "stage-1 update naming something else")
	one, err = f.db.GetLoader(s1)
	testutil.MustNoErr(t, err, "read stage 1")
	if one.OutboundDest != "TS-WAIT" {
		t.Errorf("stage 1 sends to %q after a stage-1 update, want it derived: TS-WAIT", one.OutboundDest)
	}
	if n, err := f.db.GetNode(f.stage2.ID); err != nil || (n.ParentID != nil && *n.ParentID == grpID) {
		t.Errorf("pull mode parented the stage-2 window into the wait group (err %v)", err)
	}
	// Q4: stage 2 keeps its own group in pull mode; only where stage 1 sends is
	// the wait group.
	two, err = f.db.GetLoader(s2)
	testutil.MustNoErr(t, err, "read stage 2")
	if n, err := f.db.GetNode(f.stage2.ID); err != nil || two.GroupNodeID == nil || n.ParentID == nil || *n.ParentID != *two.GroupNodeID {
		t.Errorf("pull mode: the stage-2 window stands outside stage 2's own group (group %v, err %v)", two.GroupNodeID, err)
	}
}

func TestTwoStage_DeletingStage1TakesStage2(t *testing.T) {
	t.Parallel()
	f := newTwoStageFixture(t)
	s1, s2 := f.create(t, "TS-DELETE")
	testutil.MustNoErr(t, f.loader.Delete(s1), "delete stage 1")
	all, err := f.db.ListLoaders()
	testutil.MustNoErr(t, err, "list loaders")
	for _, l := range all {
		if l.ID == s1 || l.ID == s2 {
			t.Errorf("loader %d (%s) still listed after deleting the two-stage unloader", l.ID, l.Name)
		}
	}
}

func TestCreateLoader_TakesUnloaderSettingsAtCreate(t *testing.T) {
	t.Parallel()
	f := newTwoStageFixture(t)
	id, err := f.loader.CreateLoader(LoaderCreate{Name: "TS-ONE", Role: loaders.RoleConsume, AcceptPartials: true, AutoPush: true})
	testutil.MustNoErr(t, err, "create unloader with settings")
	got, err := f.db.GetLoader(id)
	testutil.MustNoErr(t, err, "read")
	if !got.AcceptPartials || !got.AutoPush {
		t.Errorf("created with partials %v push %v, want both", got.AcceptPartials, got.AutoPush)
	}
	if _, err := f.loader.CreateLoader(LoaderCreate{Name: "TS-LOAD", Role: loaders.RoleProduce, AutoPush: true}); !errors.Is(err, ErrAutoPushProduce) {
		t.Errorf("auto push on a loader: err = %v, want ErrAutoPushProduce", err)
	}
}
