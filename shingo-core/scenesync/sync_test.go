package scenesync

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/fleet"
	"shingocore/store/nodes"
	"shingocore/store/scene"
	"shingocore/store/sceneversion"
	"time"
)

// fakeStore is an in-memory implementation of scenesync.Store. It's
// intentionally minimal — enough to drive the functions under test
// without pulling in a real Postgres connection.
type fakeStore struct {
	laneDiffs []laneDiffCall
	// scene_points keyed by area_name + "/" + instance_name.
	points map[string]*scene.Point

	// scene_edges keyed by area_name + "/" + instance_name.
	edges map[string]*scene.Edge

	// nodes keyed by ID.
	nodes  map[int64]*nodes.Node
	nextID int64

	// nodeTypes keyed by code.
	nodeTypes map[string]*nodes.NodeType

	// Knobs for error injection.
	// replaceCalls records the area name of every ReplaceAreaScene, in order,
	// so a test can assert an area was swapped as ONE operation rather than a
	// delete followed by N inserts.
	replaceCalls []string

	errDelete     error
	errUpsert     error
	errCreate     error
	errUpdate     error
	errList       error
	errListAreas  error
	errDeleteNode error
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		points:    map[string]*scene.Point{},
		edges:     map[string]*scene.Edge{},
		nodes:     map[int64]*nodes.Node{},
		nodeTypes: map[string]*nodes.NodeType{},
	}
}

func (f *fakeStore) key(areaName, instanceName string) string {
	return areaName + "/" + instanceName
}

func (f *fakeStore) UpsertScenePoint(sp *scene.Point) error {
	if f.errUpsert != nil {
		return f.errUpsert
	}
	// Copy so later mutation by the caller doesn't bleed back into our
	// recorded state.
	cp := *sp
	f.points[f.key(sp.AreaName, sp.InstanceName)] = &cp
	return nil
}

func (f *fakeStore) UpsertSceneEdge(se *scene.Edge) error {
	if f.errUpsert != nil {
		return f.errUpsert
	}
	cp := *se
	f.edges[f.key(se.AreaName, se.InstanceName)] = &cp
	return nil
}

// ReplaceAreaScene models the real transaction: the area's rows are swapped as
// a unit, and a failure leaves the PREVIOUS scene in place rather than a
// half-written one.
//
// Modelling the rollback matters — a fake that deleted first and then failed
// would let a test pass while production lost an area, which is the shape of
// bug the transaction exists to prevent.
func (f *fakeStore) ReplaceAreaScene(areaName string, points []*scene.Point, edges []*scene.Edge) error {
	f.replaceCalls = append(f.replaceCalls, areaName)
	if f.errUpsert != nil {
		return f.errUpsert
	}
	if f.errDelete != nil {
		return f.errDelete
	}
	for k, sp := range f.points {
		if sp.AreaName == areaName {
			delete(f.points, k)
		}
	}
	for k, se := range f.edges {
		if se.AreaName == areaName {
			delete(f.edges, k)
		}
	}
	for _, sp := range points {
		cp := *sp
		f.points[f.key(sp.AreaName, sp.InstanceName)] = &cp
	}
	for _, se := range edges {
		cp := *se
		f.edges[f.key(se.AreaName, se.InstanceName)] = &cp
	}
	return nil
}

func (f *fakeStore) ListSceneAreas() ([]string, error) {
	if f.errListAreas != nil {
		return nil, f.errListAreas
	}
	set := map[string]bool{}
	for _, sp := range f.points {
		set[sp.AreaName] = true
	}
	for _, se := range f.edges {
		set[se.AreaName] = true
	}
	out := make([]string, 0, len(set))
	for a := range set {
		out = append(out, a)
	}
	return out, nil
}

func (f *fakeStore) GetNodeTypeByCode(code string) (*nodes.NodeType, error) {
	nt, ok := f.nodeTypes[code]
	if !ok {
		return nil, fmt.Errorf("node type %q not found", code)
	}
	return nt, nil
}

func (f *fakeStore) GetNodeByName(name string) (*nodes.Node, error) {
	for _, n := range f.nodes {
		if n.Name == name {
			return n, nil
		}
	}
	return nil, fmt.Errorf("node %q not found", name)
}

func (f *fakeStore) CreateNode(n *nodes.Node) error {
	if f.errCreate != nil {
		return f.errCreate
	}
	f.nextID++
	n.ID = f.nextID
	f.nodes[n.ID] = n
	return nil
}

func (f *fakeStore) SetNodeZone(id int64, zone string) error {
	if f.errUpdate != nil {
		return f.errUpdate
	}
	stored, ok := f.nodes[id]
	if !ok {
		return fmt.Errorf("node id %d not found", id)
	}
	c := *stored
	c.Zone = zone
	f.nodes[id] = &c
	return nil
}

func (f *fakeStore) ListNodes() ([]*nodes.Node, error) {
	if f.errList != nil {
		return nil, f.errList
	}
	out := make([]*nodes.Node, 0, len(f.nodes))
	for _, n := range f.nodes {
		out = append(out, n)
	}
	return out, nil
}

func (f *fakeStore) DeleteNode(id int64) error {
	if f.errDeleteNode != nil {
		return f.errDeleteNode
	}
	delete(f.nodes, id)
	return nil
}

// noopLog drops every formatted log line — scenesync logs via callback
// and we don't want the tests to produce noisy output.
func noopLog(format string, args ...any) {}

// recordingLog captures log calls for assertions.
type recordingLog struct {
	lines []string
}

func (r *recordingLog) log(format string, args ...any) {
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
}

// recordingChange captures onChange invocations.
type recordingChange struct {
	events []string
}

func (r *recordingChange) on(nodeID int64, nodeName, action string) {
	r.events = append(r.events, fmt.Sprintf("%s:%s:%d", action, nodeName, nodeID))
}

// --- SyncScenePoints -------------------------------------------------

func TestSyncScenePoints_Empty(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	total, loc := SyncScenePoints(db, noopLog, nil, "", nil)
	if total != 0 {
		t.Errorf("total = %d, want 0", total)
	}
	if len(loc) != 0 {
		t.Errorf("locationSet has %d entries, want 0", len(loc))
	}
	if len(db.points) != 0 {
		t.Errorf("db.points has %d entries, want 0", len(db.points))
	}
}

func TestSyncScenePoints_AdvancedAndBins(t *testing.T) {
	t.Parallel()
	db := newFakeStore()

	areas := []fleet.SceneArea{
		{
			Name: "AreaA",
			AdvancedPoints: []fleet.ScenePoint{
				{InstanceName: "ap1", ClassName: "AP", Label: "AP1", PosX: 1, PosY: 2, PosZ: 3, Dir: 0.5, PropertiesJSON: `{"k":"v"}`},
				{InstanceName: "ap2", ClassName: "AP", Label: "AP2"},
			},
			BinLocations: []fleet.ScenePoint{
				{InstanceName: "bin1", ClassName: "BIN", PointName: "P1", GroupName: "G1", Label: "Bin1", PosX: 10, PosY: 20, PosZ: 30, PropertiesJSON: `{"g":"1"}`},
			},
		},
		{
			Name: "AreaB",
			BinLocations: []fleet.ScenePoint{
				{InstanceName: "bin2", ClassName: "BIN", Label: "Bin2"},
			},
		},
	}

	total, loc := SyncScenePoints(db, noopLog, areas, "", nil)

	// 2 advanced + 1 bin in AreaA, 1 bin in AreaB = 4 points upserted.
	if total != 4 {
		t.Errorf("total = %d, want 4", total)
	}

	// locationSet tracks bin locations only.
	if got := loc["bin1"]; got != "AreaA" {
		t.Errorf("loc[bin1] = %q, want %q", got, "AreaA")
	}
	if got := loc["bin2"]; got != "AreaB" {
		t.Errorf("loc[bin2] = %q, want %q", got, "AreaB")
	}
	if _, ok := loc["ap1"]; ok {
		t.Errorf("advanced point ap1 leaked into locationSet")
	}
	if len(loc) != 2 {
		t.Errorf("len(loc) = %d, want 2", len(loc))
	}

	// Check the db captured representative fields on at least one point.
	if sp := db.points["AreaA/ap1"]; sp == nil {
		t.Fatalf("AreaA/ap1 not persisted")
	} else {
		if sp.Label != "AP1" {
			t.Errorf("AP1 label = %q", sp.Label)
		}
		if sp.Dir != 0.5 {
			t.Errorf("AP1 dir = %v, want 0.5", sp.Dir)
		}
	}
	if sp := db.points["AreaA/bin1"]; sp == nil {
		t.Fatal("AreaA/bin1 not persisted")
	} else {
		if sp.PointName != "P1" || sp.GroupName != "G1" {
			t.Errorf("bin1 point/group = %q/%q, want P1/G1", sp.PointName, sp.GroupName)
		}
	}
}

func TestSyncScenePoints_DeletePerAreaCalled(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	// Pre-seed a stale point in AreaA that sync should nuke.
	_ = db.UpsertScenePoint(&scene.Point{AreaName: "AreaA", InstanceName: "stale"})

	areas := []fleet.SceneArea{
		{Name: "AreaA", AdvancedPoints: []fleet.ScenePoint{{InstanceName: "fresh", ClassName: "AP"}}},
	}
	_, _ = SyncScenePoints(db, noopLog, areas, "", nil)

	if _, ok := db.points["AreaA/stale"]; ok {
		t.Errorf("stale point in AreaA should have been deleted before re-upsert")
	}
	if _, ok := db.points["AreaA/fresh"]; !ok {
		t.Errorf("fresh point missing after sync")
	}
}

// TestSyncScenePoints_FailedAreaRollsBackAndIsNotCounted: a failed area keeps its
// previous scene and is not counted as synced. A failure rolls the area back, so
// nothing was synced and nothing is counted, and the area holds the scene it had
// rather than a partial one that looks complete. The sync as a whole does not
// abort: other areas proceed.
//
// Scar: the loop once upserted row by row and counted every row it tried, so on
// a failing write `total` read as points synced when it was points attempted.
func TestSyncScenePoints_FailedAreaRollsBackAndIsNotCounted(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	rec := &recordingLog{}

	// AreaA already holds a scene. It must survive a failed re-sync intact.
	_ = db.UpsertScenePoint(&scene.Point{AreaName: "AreaA", InstanceName: "existing"})
	db.errUpsert = errors.New("boom")

	areas := []fleet.SceneArea{
		{Name: "AreaA", AdvancedPoints: []fleet.ScenePoint{{InstanceName: "ap1", ClassName: "AP"}}},
	}
	total, _ := SyncScenePoints(db, rec.log, areas, "", nil)

	if total != 0 {
		t.Errorf("total = %d, want 0 — a rolled-back area synced nothing, and "+
			"reporting an attempt as a sync is a number that looks measured", total)
	}
	if _, ok := db.points["AreaA/existing"]; !ok {
		t.Error("the previous scene was lost on a failed replace — a reader must see " +
			"the whole OLD set, never a gap")
	}
	if _, ok := db.points["AreaA/ap1"]; ok {
		t.Error("a row from the failed replace was written — the swap is not atomic")
	}
	if len(rec.lines) == 0 {
		t.Error("expected a log line naming the failed area")
	}
}

// TestSyncScenePoints_ReplacesAnAreaInOneOperation: the area is swapped as one
// operation, not a delete followed by N inserts. It asserts the call sequence,
// not the outcome, which is the same either way (as
// TestSyncScenePoints_DiffsBeforeItDestroys does).
//
// Scar: the per-area delete and re-insert once ran as loose autocommit
// statements, leaving a window in which an area had no edges, and the confidence
// roll-up reading scene_edges in it lost every sample in that area to orphans.
func TestSyncScenePoints_ReplacesAnAreaInOneOperation(t *testing.T) {
	t.Parallel()
	db := newFakeStore()

	areas := []fleet.SceneArea{
		{
			Name:           "AreaA",
			AdvancedPoints: []fleet.ScenePoint{{InstanceName: "ap1", ClassName: "AP"}},
			Edges: []fleet.SceneEdge{{
				InstanceName: "LM1-LM2", ClassName: "StraightPath",
				FromName: "LM1", ToName: "LM2",
			}},
		},
	}
	if _, _ = SyncScenePoints(db, noopLog, areas, "", nil); len(db.replaceCalls) != 1 {
		t.Fatalf("ReplaceAreaScene called %d times for one area, want 1: %v",
			len(db.replaceCalls), db.replaceCalls)
	}
	if db.replaceCalls[0] != "AreaA" {
		t.Errorf("replaced %q, want AreaA", db.replaceCalls[0])
	}
	// And the points and edges went in together — a transaction that carried
	// only one of the two would still leave the other visibly out of step.
	if _, ok := db.points["AreaA/ap1"]; !ok {
		t.Error("point missing after replace")
	}
	if _, ok := db.edges["AreaA/LM1-LM2"]; !ok {
		t.Error("edge missing after replace")
	}
}

func TestSyncScenePoints_ReconcilesStaleAreas(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	// Pre-seed an area the fleet no longer reports (removed from RDS), with both
	// a point and an edge — these are the ghost map marks the reconcile sweeps.
	_ = db.UpsertScenePoint(&scene.Point{AreaName: "GhostArea", InstanceName: "ghost-pt"})
	_ = db.UpsertSceneEdge(&scene.Edge{AreaName: "GhostArea", InstanceName: "ghost-edge"})

	// The fleet now reports only RealArea.
	areas := []fleet.SceneArea{
		{
			Name:           "RealArea",
			AdvancedPoints: []fleet.ScenePoint{{InstanceName: "ap1", ClassName: "AP"}},
			// Endpoint names, because an edge without them has no lane key
			// and scene sync now refuses to store it — see
			// RejectUnnameableEdge. A fixture that omitted them was
			// asserting that the defect gets written.
			Edges: []fleet.SceneEdge{{InstanceName: "e1", FromName: "LM1", ToName: "LM2"}},
		},
	}
	_, _ = SyncScenePoints(db, noopLog, areas, "", nil)

	if _, ok := db.points["GhostArea/ghost-pt"]; ok {
		t.Errorf("stale area point not swept (ghost would persist on the Robot Map)")
	}
	if _, ok := db.edges["GhostArea/ghost-edge"]; ok {
		t.Errorf("stale area edge not swept")
	}
	if _, ok := db.points["RealArea/ap1"]; !ok {
		t.Errorf("real area point missing after sync")
	}
	if _, ok := db.edges["RealArea/e1"]; !ok {
		t.Errorf("real area edge missing after sync")
	}
}

func TestSyncScenePoints_EmptyPayloadDoesNotSweep(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	// An empty fetch is far likelier a transient fleet hiccup than "every area
	// was removed" — the reconcile must NOT wipe the scene in that case.
	_ = db.UpsertScenePoint(&scene.Point{AreaName: "AreaA", InstanceName: "keep-pt"})
	_ = db.UpsertSceneEdge(&scene.Edge{AreaName: "AreaA", InstanceName: "keep-edge"})

	_, _ = SyncScenePoints(db, noopLog, nil, "", nil)

	if _, ok := db.points["AreaA/keep-pt"]; !ok {
		t.Errorf("empty payload wrongly swept existing scene point")
	}
	if _, ok := db.edges["AreaA/keep-edge"]; !ok {
		t.Errorf("empty payload wrongly swept existing scene edge")
	}
}

// --- SyncFleetNodes --------------------------------------------------

func TestSyncFleetNodes_CreatesMissingNodes(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	db.nodeTypes["STAG"] = &nodes.NodeType{ID: 7, Code: "STAG"}
	rc := &recordingChange{}

	loc := map[string]string{
		"bin1": "AreaA",
		"bin2": "AreaB",
	}

	created, deleted := SyncFleetNodes(db, noopLog, rc.on, loc)
	if created != 2 {
		t.Errorf("created = %d, want 2", created)
	}
	if deleted != 0 {
		t.Errorf("deleted = %d, want 0", deleted)
	}

	// Both new nodes should carry the STAG type id.
	for _, n := range db.nodes {
		if n.NodeTypeID == nil || *n.NodeTypeID != 7 {
			t.Errorf("node %q NodeTypeID = %v, want *7", n.Name, n.NodeTypeID)
		}
		if !n.Enabled {
			t.Errorf("node %q Enabled = false, want true", n.Name)
		}
	}

	// At least one "created" event should have been emitted per new node.
	if len(rc.events) != 2 {
		t.Errorf("onChange events = %v, want 2 created events", rc.events)
	}
}

func TestSyncFleetNodes_UpdatesZoneOnExisting(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	db.nodeTypes["STAG"] = &nodes.NodeType{ID: 1, Code: "STAG"}

	// Pre-existing node with wrong zone.
	_ = db.CreateNode(&nodes.Node{Name: "bin1", Zone: "OLD", Enabled: true})

	loc := map[string]string{"bin1": "AreaA"}
	created, deleted := SyncFleetNodes(db, noopLog, nil, loc)
	if created != 0 {
		t.Errorf("created = %d, want 0 (node pre-existed)", created)
	}
	if deleted != 0 {
		t.Errorf("deleted = %d, want 0", deleted)
	}

	n, err := db.GetNodeByName("bin1")
	testutil.MustNoErr(t, err, "bin1 disappeared")
	if n.Zone != "AreaA" {
		t.Errorf("Zone = %q, want %q (zone should have been reconciled)", n.Zone, "AreaA")
	}
}

// TestSyncFleetNodes_AFleetLocationWithNoName: a bin location the fleet's map
// gives no name is not made a node, and the sync says so in one line naming its
// area; the named location beside it is made one.
func TestSyncFleetNodes_AFleetLocationWithNoName(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	db.nodeTypes["STAG"] = &nodes.NodeType{ID: 7, Code: "STAG"}
	said := &recordingLog{}

	created, _ := SyncFleetNodes(db, said.log, nil, map[string]string{" ": "AreaA", "bin1": "AreaB"})
	if created != 1 {
		t.Errorf("created = %d, want 1 (bin1 only)", created)
	}
	if _, err := db.GetNodeByName("bin1"); err != nil {
		t.Errorf("bin1 not made a node: %v", err)
	}
	for _, n := range db.nodes {
		if nodes.NameIsBlank(n.Name) {
			t.Errorf("node %d made with no name (%q)", n.ID, n.Name)
		}
	}
	var lines []string
	for _, l := range said.lines {
		if strings.Contains(l, "has no name") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], `"AreaA"`) {
		t.Errorf("the sync said %q about the nameless location, want one line naming area AreaA", lines)
	}
}

func TestSyncFleetNodes_DeletesNodesNotInScene(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	db.nodeTypes["STAG"] = &nodes.NodeType{ID: 1, Code: "STAG"}

	// A physical node not referenced by locationSet must be deleted.
	_ = db.CreateNode(&nodes.Node{Name: "bin-ghost", Enabled: true})

	// A synthetic node must NOT be deleted even if missing from the scene.
	_ = db.CreateNode(&nodes.Node{Name: "group1", IsSynthetic: true, Enabled: true})

	// A child node must NOT be deleted — its ParentID is set.
	parentID := int64(42)
	_ = db.CreateNode(&nodes.Node{Name: "child-bin", ParentID: &parentID, Enabled: true})

	// A nameless node must NOT be deleted.
	_ = db.CreateNode(&nodes.Node{Name: "", Enabled: true})

	rc := &recordingChange{}
	loc := map[string]string{} // scene now has no bins at all
	created, deleted := SyncFleetNodes(db, noopLog, rc.on, loc)

	if created != 0 {
		t.Errorf("created = %d, want 0", created)
	}
	if deleted != 1 {
		t.Errorf("deleted = %d, want 1 (only bin-ghost qualifies)", deleted)
	}

	// Walk remaining nodes: bin-ghost must be gone, the others must remain.
	names := map[string]bool{}
	for _, n := range db.nodes {
		names[n.Name] = true
	}
	if names["bin-ghost"] {
		t.Errorf("bin-ghost was not deleted")
	}
	if !names["group1"] || !names["child-bin"] || !names[""] {
		t.Errorf("protected nodes were unexpectedly deleted; remaining = %v", names)
	}

	// Check we emitted exactly one "deleted" event.
	deletedEvents := 0
	for _, e := range rc.events {
		if len(e) >= len("deleted:") && e[:len("deleted:")] == "deleted:" {
			deletedEvents++
		}
	}
	if deletedEvents != 1 {
		t.Errorf("deleted events = %d, want 1; events = %v", deletedEvents, rc.events)
	}
}

func TestSyncFleetNodes_NoNodeTypeStillCreates(t *testing.T) {
	t.Parallel()
	// Absence of the STAG node type should not stop node creation —
	// NodeTypeID is just left nil.
	db := newFakeStore()

	loc := map[string]string{"bin1": "AreaA"}
	created, _ := SyncFleetNodes(db, noopLog, nil, loc)
	if created != 1 {
		t.Errorf("created = %d, want 1", created)
	}
	n, err := db.GetNodeByName("bin1")
	testutil.MustNoErr(t, err, "bin1 not created")
	if n.NodeTypeID != nil {
		t.Errorf("NodeTypeID = %v, want nil when STAG lookup fails", n.NodeTypeID)
	}
}

// --- UpdateNodeZones -------------------------------------------------

func TestUpdateNodeZones_OverwriteTrue(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	_ = db.CreateNode(&nodes.Node{Name: "a", Zone: "OLD"})
	_ = db.CreateNode(&nodes.Node{Name: "b", Zone: ""})
	_ = db.CreateNode(&nodes.Node{Name: "c", Zone: "KEEP"}) // not in locationSet
	_ = db.CreateNode(&nodes.Node{Name: "", Zone: "IGN"})   // nameless → skipped

	loc := map[string]string{
		"a": "AREA1",
		"b": "AREA2",
	}
	rc := &recordingChange{}
	UpdateNodeZones(db, noopLog, rc.on, loc, true)

	na, _ := db.GetNodeByName("a")
	nb, _ := db.GetNodeByName("b")
	nc, _ := db.GetNodeByName("c")
	if na.Zone != "AREA1" {
		t.Errorf("a.Zone = %q, want AREA1", na.Zone)
	}
	if nb.Zone != "AREA2" {
		t.Errorf("b.Zone = %q, want AREA2", nb.Zone)
	}
	if nc.Zone != "KEEP" {
		t.Errorf("c.Zone = %q, want KEEP (not in locationSet)", nc.Zone)
	}
	if len(rc.events) != 2 {
		t.Errorf("update events = %d, want 2", len(rc.events))
	}
}

func TestUpdateNodeZones_OverwriteFalse(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	_ = db.CreateNode(&nodes.Node{Name: "a", Zone: "OLD"}) // non-empty → skipped
	_ = db.CreateNode(&nodes.Node{Name: "b", Zone: ""})    // empty → filled

	loc := map[string]string{
		"a": "AREA1",
		"b": "AREA2",
	}
	UpdateNodeZones(db, noopLog, nil, loc, false)

	na, _ := db.GetNodeByName("a")
	nb, _ := db.GetNodeByName("b")
	if na.Zone != "OLD" {
		t.Errorf("a.Zone = %q, want OLD (overwrite=false must not clobber)", na.Zone)
	}
	if nb.Zone != "AREA2" {
		t.Errorf("b.Zone = %q, want AREA2 (overwrite=false should still fill empty)", nb.Zone)
	}
}

func TestUpdateNodeZones_ListError(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	db.errList = errors.New("list exploded")
	rec := &recordingLog{}

	// Must not panic; must log the failure.
	UpdateNodeZones(db, rec.log, nil, map[string]string{"a": "X"}, true)
	if len(rec.lines) == 0 {
		t.Errorf("expected a log line on ListNodes error")
	}
}

// staleListStore lists copies of the rows, as a database read does, then lets
// a concurrent write land before the sync writes anything back.
type staleListStore struct {
	*fakeStore
	afterList func()
}

func (s *staleListStore) ListNodes() ([]*nodes.Node, error) {
	listed, err := s.fakeStore.ListNodes()
	copies := make([]*nodes.Node, len(listed))
	for i, n := range listed {
		c := *n
		copies[i] = &c
	}
	if s.afterList != nil {
		s.afterList()
		s.afterList = nil
	}
	return copies, err
}

// TestUpdateNodeZones_AParentWrittenMeanwhile: a node's parent and depth are
// written (a lane layout saved) between the zone fix's read and its write. The
// zone fix writes the zone alone, so the layout stands: the layout write's one
// transaction is only whole if no other writer puts a stale parent or depth
// back.
func TestUpdateNodeZones_AParentWrittenMeanwhile(t *testing.T) {
	t.Parallel()
	db := &staleListStore{fakeStore: newFakeStore()}
	_ = db.CreateNode(&nodes.Node{Name: "a", Zone: "OLD"})
	lane, three := int64(7), 3
	db.afterList = func() {
		n, err := db.GetNodeByName("a")
		testutil.MustNoErr(t, err, "read a before the zone write")
		moved := *n
		moved.ParentID, moved.Depth = &lane, &three
		db.nodes[n.ID] = &moved
	}
	UpdateNodeZones(db, noopLog, nil, map[string]string{"a": "AREA1"}, true)

	got, err := db.GetNodeByName("a")
	testutil.MustNoErr(t, err, "read a after the zone fix")
	if got.Zone != "AREA1" {
		t.Errorf("zone = %q, want AREA1", got.Zone)
	}
	if got.ParentID == nil || *got.ParentID != lane || got.Depth == nil || *got.Depth != three {
		t.Errorf("parent %v depth %v, want %d and %d: the zone fix writes the zone alone", got.ParentID, got.Depth, lane, three)
	}
}

// --- Sync ------------------------------------------------------------

// fakeSyncer implements fleet.SceneSyncer in-process.
type fakeSyncer struct {
	areas []fleet.SceneArea
	err   error
}

func (f *fakeSyncer) GetSceneAreas() ([]fleet.SceneArea, error) {
	return f.areas, f.err
}

func TestSync_HappyPath(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	db.nodeTypes["STAG"] = &nodes.NodeType{ID: 1, Code: "STAG"}

	syncer := &fakeSyncer{
		areas: []fleet.SceneArea{
			{
				Name: "AreaA",
				AdvancedPoints: []fleet.ScenePoint{
					{InstanceName: "ap1", ClassName: "AP"},
				},
				BinLocations: []fleet.ScenePoint{
					{InstanceName: "bin1", ClassName: "BIN"},
				},
			},
		},
	}
	var running atomic.Bool

	total, created, deleted, err := Sync(db, noopLog, nil, syncer, &running, "", nil)
	testutil.MustNoErr(t, err, "Sync")
	if total != 2 {
		t.Errorf("total = %d, want 2", total)
	}
	if created != 1 {
		t.Errorf("created = %d, want 1", created)
	}
	if deleted != 0 {
		t.Errorf("deleted = %d, want 0", deleted)
	}

	// After completion, the running flag should be back to false so a
	// second Sync can proceed.
	if running.Load() {
		t.Errorf("running flag still true after Sync completed")
	}
}

func TestSync_RejectsConcurrent(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	syncer := &fakeSyncer{}
	var running atomic.Bool
	running.Store(true) // pretend another Sync is already going

	_, _, _, err := Sync(db, noopLog, nil, syncer, &running, "", nil)
	if err == nil {
		t.Fatal("Sync returned nil error while another run was in progress")
	}
	// The running flag must remain true — the guarded run didn't start,
	// so it must not clear it on exit. This also guards against the
	// classic deferred-Store-false footgun.
	if !running.Load() {
		t.Errorf("running flag = false; guard path wrongly cleared it")
	}
}

func TestSync_SyncerError(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	wantErr := errors.New("fleet down")
	syncer := &fakeSyncer{err: wantErr}
	var running atomic.Bool

	total, created, deleted, err := Sync(db, noopLog, nil, syncer, &running, "", nil)
	if !errors.Is(err, wantErr) {
		t.Errorf("err = %v, want %v", err, wantErr)
	}
	if total != 0 || created != 0 || deleted != 0 {
		t.Errorf("counts on error: total=%d created=%d deleted=%d; want 0/0/0", total, created, deleted)
	}
	// Guard should be released after an error so the next call isn't
	// permanently blocked.
	if running.Load() {
		t.Errorf("running flag still true after Sync errored out")
	}
}

// ListSceneEdges returns what is stored, so the lane diff can run before the
// replace destroys it.
func (f *fakeStore) ListSceneEdges() ([]*scene.Edge, error) {
	out := make([]*scene.Edge, 0, len(f.edges))
	for _, e := range f.edges {
		out = append(out, e)
	}
	return out, nil
}

// ApplyLaneVersions records what the diff saw. The fake keeps the calls
// rather than dropping them: the ORDER matters — the diff has to run while
// the previous geometry still exists — and a fake that silently succeeded
// would let that regress unnoticed.
func (f *fakeStore) ApplyLaneVersions(source, gateHash string, observedAt time.Time,
	previousSync *time.Time, areas []string, lanes []sceneversion.Lane) (sceneversion.DiffResult, error) {
	f.laneDiffs = append(f.laneDiffs, laneDiffCall{
		Source: source, GateHash: gateHash, Areas: areas, Lanes: lanes,
		EdgesAtCallTime: len(f.edges),
	})
	return sceneversion.DiffResult{DiffID: int64(len(f.laneDiffs))}, nil
}

// laneDiffCall records one ApplyLaneVersions call and, critically, how many
// edges were still stored when it happened.
type laneDiffCall struct {
	Source          string
	GateHash        string
	Areas           []string
	Lanes           []sceneversion.Lane
	EdgesAtCallTime int
}

// TestSyncFleetNodes_FailedDeleteIsNotCounted: a node the store refused to delete
// is neither counted as deleted nor announced as one.
func TestSyncFleetNodes_FailedDeleteIsNotCounted(t *testing.T) {
	t.Parallel()
	db := newFakeStore()
	db.nodeTypes["STAG"] = &nodes.NodeType{ID: 1, Code: "STAG"}
	_ = db.CreateNode(&nodes.Node{Name: "bin-ghost", Enabled: true})
	db.errDeleteNode = errors.New("still referenced")

	rc := &recordingChange{}
	_, deleted := SyncFleetNodes(db, noopLog, rc.on, map[string]string{})
	if deleted != 0 {
		t.Errorf("deleted = %d, want 0 — the delete failed", deleted)
	}
	for _, e := range rc.events {
		if strings.HasPrefix(e, "deleted:") {
			t.Errorf("a failed delete was announced: %v", rc.events)
		}
	}
}
