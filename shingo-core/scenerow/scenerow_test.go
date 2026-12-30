package scenerow

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/scenerow/scenerowtest"
)

func fixture() *Scene { return New(scenerowtest.Points(), scenerowtest.Edges()) }

// TestRead_EveryShapeOfTheFixture pins each shape the map can show a set of
// slots to be, over the synthetic scene (scenerowtest), whose areas stand one
// shape each. The row's way in is drawn as cubics with their handles on the
// chord, so the row is read from measured geometry and not from the class.
func TestRead_EveryShapeOfTheFixture(t *testing.T) {
	t.Parallel()
	s := fixture()
	cases := []struct {
		slots []string
		shape Shape
		line  string
	}{
		{[]string{"ROW_3", "ROW_1", "ROW_4", "ROW_2"}, Row, "One row of 4, entered from LM10."},
		{[]string{"SEP_1", "SEP_2"}, Separate, "2 spots, each reached on its own."},
		{[]string{"THRU_1", "THRU_2", "THRU_3"}, TwoWaysIn, "The map shows more than one way in: LM31 and LM32."},
		{[]string{"SIDE_A", "SIDE_B", "SIDE_C"}, BothSides, "The map shows these slots on more than one side of LM41."},
		{[]string{"PAIR_1", "PAIR_2"}, OnePoint, "PAIR_1 and PAIR_2 share one point on the map."},
		{[]string{"SHARE_1"}, SharedPoint, "AP61 carries 2 bin locations, so the map cannot place SHARE_1."},
		{[]string{"ROW_1", "GHOST_1"}, NoBinLocation, "The map has no bin location for GHOST_1."},
		{[]string{"ROW_2", "SEP_1"}, Mixed, "The map does not show these slots as one row."},
	}
	for _, c := range cases {
		r := s.Read(c.slots)
		if r.Shape != c.shape || r.Line != c.line {
			t.Errorf("Read(%v) = %s %q, want %s %q", c.slots, r.Shape, r.Line, c.shape, c.line)
		}
		if (r.Shape == Row) != (r.WayIn != "") {
			t.Errorf("Read(%v): a way in only for a row, got %q on %s", c.slots, r.WayIn, r.Shape)
		}
	}
	row := s.Read([]string{"ROW_3", "ROW_1", "ROW_4", "ROW_2"})
	if want := []string{"ROW_1", "ROW_2", "ROW_3", "ROW_4"}; !reflect.DeepEqual(row.Order, want) {
		t.Errorf("row order = %v, want front to back %v", row.Order, want)
	}
	if want := []string{"AP11", "AP12", "AP13", "AP14"}; !reflect.DeepEqual(row.Path, want) {
		t.Errorf("row path = %v, want %v", row.Path, want)
	}
	if r := New(nil, nil).Read([]string{"ROW_1"}); r.Shape != NoScene || r.Line != "Sync the map to check the layout." {
		t.Errorf("no scene: got %s %q", r.Shape, r.Line)
	}
}

// TestEnteredFrom_TheMarkInFrontOfASlot: the mark an edge leads from into the
// slot's action point. THRU_2 has two and takes the first by name, whichever
// edge the scene lists first; ROW_1's is the row's own; with its mark's edge
// drawn from a neighbour's point, SEP_1 has none.
func TestEnteredFrom_TheMarkInFrontOfASlot(t *testing.T) {
	t.Parallel()
	turned := scenerowtest.Edges()
	slices.Reverse(turned)
	behind := scenerowtest.Edges()
	for _, e := range behind {
		if e.FromName == "LM21" && e.ToName == "AP21" {
			e.FromName = "AP22"
		}
	}
	twice := append(scenerowtest.Points(), &domain.ScenePoint{AreaName: "AREA-U", InstanceName: "SEP_1",
		ClassName: "GeneralLocation", PointName: "AP21"})
	unplaced := slices.DeleteFunc(scenerowtest.Points(), func(p *domain.ScenePoint) bool { return p.InstanceName == "AP21" })
	for name, c := range map[string]struct {
		s          *Scene
		slot, mark string
	}{
		"its own mark":               {fixture(), "SEP_1", "LM21"},
		"two marks":                  {fixture(), "THRU_2", "LM31"},
		"two marks, the edges about": {New(scenerowtest.Points(), turned), "THRU_2", "LM31"},
		"a row's slot":               {fixture(), "ROW_1", "LM10"},
		"only a neighbour leads in":  {New(scenerowtest.Points(), behind), "SEP_1", ""},
		"in two areas":               {New(twice, scenerowtest.Edges()), "SEP_1", ""},
		"its point not on the map":   {New(unplaced, scenerowtest.Edges()), "SEP_1", ""},
		"not on the map":             {fixture(), "GHOST_1", ""},
		"no map":                     {New(nil, nil), "SEP_1", ""},
	} {
		if mark := c.s.EnteredFrom(c.slot); mark != c.mark {
			t.Errorf("%s: EnteredFrom(%s) = %q, want %q", name, c.slot, mark, c.mark)
		}
	}
}

// sceneDB is a stored scene whose reads can fail.
type sceneDB struct{ pointsErr, edgesErr error }

func (db sceneDB) ListScenePoints() ([]*domain.ScenePoint, error) {
	return scenerowtest.Points(), db.pointsErr
}

func (db sceneDB) ListSceneEdges() ([]*domain.SceneEdge, error) {
	return scenerowtest.Edges(), db.edgesErr
}

// TestLoad_BothHalvesOrNone: a scene is the stored points and edges together. A
// half that did not read is an error and no scene, for a map without its edges
// answers "no way in" where it should say it cannot tell.
func TestLoad_BothHalvesOrNone(t *testing.T) {
	t.Parallel()
	s, err := Load(sceneDB{})
	testutil.MustNoErr(t, err, "load the scene")
	if mark := s.EnteredFrom("SEP_1"); mark != "LM21" {
		t.Errorf("the loaded scene enters SEP_1 from %q, want LM21", mark)
	}
	down := errors.New("down")
	for half, db := range map[string]sceneDB{"points": {pointsErr: down}, "edges": {edgesErr: down}} {
		if s, err := Load(db); s != nil || !errors.Is(err, down) || !strings.Contains(err.Error(), half) {
			t.Errorf("%s unread: Load = %v, %v; want no scene and an error that names them", half, s, err)
		}
	}
}

// TestRead_ABentWayInIsMeasuredAsItsCurve: the same row with the back slot's
// way in bowed a metre off its chord no longer passes the slots in front, so it
// is no row. A reader of the chord alone would still call it one.
func TestRead_ABentWayInIsMeasuredAsItsCurve(t *testing.T) {
	t.Parallel()
	edges := scenerowtest.Edges()
	for _, e := range edges {
		if e.FromName == "LM10" && e.ToName == "AP14" {
			c1x, c2x := 1.5, 1.5
			e.Ctrl1X, e.Ctrl2X = &c1x, &c2x
		}
	}
	r := New(scenerowtest.Points(), edges).Read([]string{"ROW_1", "ROW_2", "ROW_3", "ROW_4"})
	if r.Shape == Row {
		t.Fatalf("a way in bowed off the row read as a row: %+v", r)
	}
}

// TestCandidates_GreyTheWayInThePathAndTheLastWayOut pins the three reasons a
// point is greyed for the fixture's row (LM10 has two ways out, LM20 and LM30)
// and that a point the rules have nothing against is offered; each with its
// kind, and no reason exactly on the kinds that may be picked (pickable, and
// no-route: TestCandidates_KindAPointWithNoRouteToTheWayIn).
func TestCandidates_GreyTheWayInThePathAndTheLastWayOut(t *testing.T) {
	t.Parallel()
	s := fixture()
	lane := MouthOf("LANE-T", s.Read([]string{"ROW_1", "ROW_2", "ROW_3", "ROW_4"}))
	reasons := func(picked ...string) map[string]Candidate {
		out := map[string]Candidate{}
		for _, c := range s.Candidates([]LaneMouth{lane}, picked) {
			if (c.Kind == KindPickable || c.Kind == KindNoRoute) != (c.Reason == "") {
				t.Errorf("picked %v: %s is %q with reason %q: pickable and no-route are the kinds of no reason, and only they",
					picked, c.Name, c.Kind, c.Reason)
			}
			out[c.Name] = c
		}
		return out
	}
	got := reasons()
	for name, want := range map[string]Candidate{
		"LM10": {Reason: "The lane's way in", Kind: KindWayIn},
		"AP12": {Reason: "On the lane's path", Kind: KindOnPath},
		"LM20": {Kind: KindPickable},
		"LM30": {Kind: KindPickable},
		"LM50": {Kind: KindPickable},
	} {
		if c, ok := got[name]; !ok || c.Reason != want.Reason || c.Kind != want.Kind {
			t.Errorf("no spot picked: %s = %q %q (listed %v), want %q %q", name, c.Reason, c.Kind, ok, want.Reason, want.Kind)
		}
	}
	if _, listed := got["ROW_1"]; listed {
		t.Error("a bin location is listed as a candidate; it is no vertex of the network")
	}
	got = reasons("LM20")
	if c := got["LM30"]; c.Reason != "With LM20, closes both ways out" || c.Kind != KindClosesExits {
		t.Errorf("LM20 picked: LM30 = %q %q, want the closing reason, %q", c.Reason, c.Kind, KindClosesExits)
	}
	if c := got["LM50"]; c.Reason != "" || c.Kind != KindPickable {
		t.Errorf("LM20 picked: LM50 = %q %q, want none, pickable (LM30 still leads out)", c.Reason, c.Kind)
	}
	if c := got["LM20"]; c.Reason != "" || c.Kind != KindPickable {
		t.Errorf("LM20 picked: LM20 itself = %q %q, want no reason, pickable, so it can be taken off", c.Reason, c.Kind)
	}
}

// TestCandidates_KindAPointWithNoRouteToTheWayIn: SYN-SIDE's lane behind
// LM41, whose rows only leave it. No route reaches LM41 from LM50, nor from
// AP45 (LM41 reaches it, nothing comes back): each is no-route with no reason,
// so it may still be picked, and keeps the kind once picked. The way in and
// the path keep their own. For SYN-ROW's lane LM50 drives to LM10, and LM41's
// island, which reaches nothing else, is no-route. The kind is the read that
// marks a stored spot (GroupMap.SpotsNoRoute), one rule for both. A drive
// through the lane's own path is no route: X reaches W only through P.
func TestCandidates_KindAPointWithNoRouteToTheWayIn(t *testing.T) {
	t.Parallel()
	s := fixture()
	side := MouthOf("SYN-SIDE-L1", s.Read([]string{"SIDE_B", "SIDE_A"}))
	row := MouthOf("SYN-ROW-L1", s.Read([]string{"ROW_1", "ROW_2", "ROW_3", "ROW_4"}))
	if side.WayIn != "LM41" || row.WayIn != "LM10" {
		t.Fatalf("ways in %q %q, want LM41 LM10: the fixture moved", side.WayIn, row.WayIn)
	}
	for _, c := range []struct {
		lane   LaneMouth
		picked []string
		name   string
		want   Candidate
	}{
		{side, nil, "LM50", Candidate{Kind: KindNoRoute}},
		{side, nil, "AP45", Candidate{Kind: KindNoRoute}},
		{side, []string{"LM50"}, "LM50", Candidate{Kind: KindNoRoute}},
		{side, nil, "LM41", Candidate{Reason: "The lane's way in", Kind: KindWayIn}},
		{side, nil, "AP43", Candidate{Reason: "On the lane's path", Kind: KindOnPath}},
		{row, nil, "LM50", Candidate{Kind: KindPickable}},
		{row, nil, "AP45", Candidate{Kind: KindNoRoute}},
	} {
		var got *Candidate
		for _, x := range s.Candidates([]LaneMouth{c.lane}, c.picked) {
			if x.Name == c.name {
				got = &x
			}
		}
		if got == nil || got.Reason != c.want.Reason || got.Kind != c.want.Kind {
			t.Errorf("%s, picked %v: %s = %+v, want %q %q", c.lane.Lane, c.picked, c.name, got, c.want.Reason, c.want.Kind)
		}
	}
	for _, l := range []LaneMouth{side, row} {
		for _, c := range s.Candidates([]LaneMouth{l}, nil) {
			if c.Kind != KindPickable && c.Kind != KindNoRoute {
				continue
			}
			marked := s.noRoute([]LaneMouth{l}, []string{c.Name})
			if (c.Kind == KindNoRoute) != (len(marked) == 1) {
				t.Errorf("%s: %s is %q but the stored-spot read marks %v: one rule for both", l.Lane, c.Name, c.Kind, marked)
			}
		}
	}
	pt := func(n string, x float64) *domain.ScenePoint {
		return &domain.ScenePoint{AreaName: "A", InstanceName: n, ClassName: "LocationMark", PosX: x}
	}
	edge := func(a, b string) *domain.SceneEdge {
		return &domain.SceneEdge{AreaName: "A", InstanceName: a + "-" + b, FromName: a, ToName: b}
	}
	through := New([]*domain.ScenePoint{pt("W", 0), pt("P", 1), pt("X", 2)}, []*domain.SceneEdge{edge("W", "P"), edge("P", "W"), edge("X", "P")})
	lane := LaneMouth{Lane: "L", Area: "A", WayIn: "W", Path: []string{"P"}}
	if got := through.noRoute([]LaneMouth{lane}, []string{"X"}); !reflect.DeepEqual(got, []string{"X"}) {
		t.Errorf("X drives to W only through the lane's path P: marked %v, want [X]", got)
	}
}

// TestDriveToWayIn_MeasuresTheDriveNotTheLine pins the length dispatch sends
// the first robot by: the drive from a spot to the lane's way in along the rows
// in their direction, each row measured as its curve, never through the lane's
// own path (toWayIn's walk); none for a spot no route joins, one the scene does
// not hold, or a lane the map could not read. A1 stands nearest the way in by
// straight line and furthest by the drive.
func TestDriveToWayIn_MeasuresTheDriveNotTheLine(t *testing.T) {
	t.Parallel()
	pt := func(n string, x, y float64) *domain.ScenePoint {
		return &domain.ScenePoint{AreaName: "A", InstanceName: n, ClassName: "LocationMark", PosX: x, PosY: y}
	}
	at := map[string][2]float64{"W": {0, 0}, "P": {0, -1}, "A1": {1, 0}, "B": {1, 5}, "C": {3, 0},
		"D": {-1, -1}, "E": {-4, -1}, "G": {0, 2}, "X": {5, 5}}
	var points []*domain.ScenePoint
	for n, p := range at {
		points = append(points, pt(n, p[0], p[1]))
	}
	edge := func(a, b string) *domain.SceneEdge {
		return &domain.SceneEdge{AreaName: "A", InstanceName: a + "-" + b, FromName: a, ToName: b,
			FromX: at[a][0], FromY: at[a][1], ToX: at[b][0], ToY: at[b][1]}
	}
	bowed := edge("G", "W")
	c1x, c1y, c2x, c2y := 2.0, 2.0, 2.0, 0.0
	bowed.Ctrl1X, bowed.Ctrl1Y, bowed.Ctrl2X, bowed.Ctrl2Y = &c1x, &c1y, &c2x, &c2y
	s := New(points, []*domain.SceneEdge{
		edge("W", "P"), edge("P", "W"), // the lane
		edge("A1", "B"), edge("B", "W"), // A1's one way round
		edge("C", "W"),
		edge("D", "P"), edge("D", "E"), edge("E", "W"), // D's short way crosses the path
		bowed,
		edge("W", "X"), // X is a vertex no row leaves
	})
	lane := LaneMouth{Lane: "L", Area: "A", WayIn: "W", Path: []string{"P"}}
	got := s.DriveToWayIn(lane, []string{"A1", "C", "D", "G", "X", "GONE", "W"})
	near := func(v, want float64) bool { return math.Abs(v-want) < 1e-6 }
	if !near(got[1], 3) || !near(got[6], 0) {
		t.Errorf("C drives 3 m straight in and the way in is 0 m from itself: got %v and %v", got[1], got[6])
	}
	if !near(got[0], 5+math.Sqrt(26)) || got[0] <= got[1] {
		t.Errorf("A1 = %v, want %v: the drive round by B, not the 1 m line, so C is nearer", got[0], 5+math.Sqrt(26))
	}
	if !near(got[2], 3+math.Sqrt(17)) {
		t.Errorf("D = %v, want %v by E: the 2 m through the lane's own path is no way to its way in", got[2], 3+math.Sqrt(17))
	}
	if got[3] < 2.2 || got[3] > 6 {
		t.Errorf("G = %v, want its row measured as the curve: past its 2 m chord, inside its 6 m handles", got[3])
	}
	for i, n := range []string{"X", "GONE"} {
		if !math.IsInf(got[4+i], 1) {
			t.Errorf("%s = %v, want +Inf: no route reaches the way in from it", n, got[4+i])
		}
	}
	for _, d := range s.DriveToWayIn(LaneMouth{Lane: "U"}, []string{"C"}) {
		if !math.IsInf(d, 1) {
			t.Errorf("a lane the map could not read: %v, want +Inf", d)
		}
	}
}

// TestCheck_RefusesWhatTheCandidatesGrey pins the server's refusal over the
// same rules, plus a name the synced scene does not hold, and that with no
// scene synced nothing is refused (the screen says the names are not checked).
func TestCheck_RefusesWhatTheCandidatesGrey(t *testing.T) {
	t.Parallel()
	s := fixture()
	lane := MouthOf("LANE-T", s.Read([]string{"ROW_1", "ROW_2", "ROW_3", "ROW_4"}))
	lanes := []LaneMouth{lane}
	for _, c := range []struct {
		picked []string
		want   string
	}{
		{[]string{"LM10"}, "LM10 is the lane's way in."},
		{[]string{"AP13"}, "AP13 is on the lane's path."},
		{[]string{"LM999"}, "LM999 is not a point on the map."},
		{[]string{"LM20", "LM30"}, "LM20 and LM30 close every way out of LANE-T."},
	} {
		refused := s.Check(lanes, c.picked)
		if len(refused) != 1 || refused[0].Reason != c.want {
			t.Errorf("Check(%v) = %+v, want one refusal %q", c.picked, refused, c.want)
		}
	}
	for _, ok := range [][]string{{"LM20"}, {"LM20", "LM50"}, nil} {
		if refused := s.Check(lanes, ok); len(refused) != 0 {
			t.Errorf("Check(%v) = %+v, want none", ok, refused)
		}
	}
	if refused := New(nil, nil).Check(lanes, []string{"LM999", "LM10"}); refused != nil {
		t.Errorf("no scene synced: Check refused %+v, want nothing checked", refused)
	}
	if refused := s.Check([]LaneMouth{{Lane: "UNREAD"}}, []string{"LM10"}); len(refused) != 0 {
		t.Errorf("a lane the map cannot read refuses only unknown names; got %+v", refused)
	}
}

// TestReadGroup_SuggestsARowAndMarksALaneTheMapDisagreesWith pins the group
// reading behind GET /api/nodegroup/layout and the card mark: a flat group the
// map shows as a row is suggested front to back; a lane stored in the map's
// order agrees; one stored in another order differs; a lane the map cannot
// read is not checked rather than agreeing.
func TestReadGroup_SuggestsARowAndMarksALaneTheMapDisagreesWith(t *testing.T) {
	t.Parallel()
	s := fixture()
	row := []Slot{{3, "ROW_3"}, {1, "ROW_1"}, {4, "ROW_4"}, {2, "ROW_2"}}
	front := []Slot{{1, "ROW_1"}, {2, "ROW_2"}, {3, "ROW_3"}, {4, "ROW_4"}}
	back := []Slot{{4, "ROW_4"}, {3, "ROW_3"}, {2, "ROW_2"}, {1, "ROW_1"}}

	flat := s.ReadGroup(Group{Direct: row})
	if flat.Suggest == nil || flat.Suggest.WayIn != "LM10" || !reflect.DeepEqual(flat.Suggest.Slots, []int64{1, 2, 3, 4}) {
		t.Errorf("flat row: suggest = %+v, want LM10 [1 2 3 4]", flat.Suggest)
	}
	if flat.Line != "One row of 4, entered from LM10." || flat.Mark != MarkRow {
		t.Errorf("flat row: line %q mark %q", flat.Line, flat.Mark)
	}

	agrees := s.ReadGroup(Group{Lanes: []Lane{{ID: 9, Name: "LANE-T", Slots: front}}, WaitPoints: []string{"LM20"}})
	if l := agrees.Lanes[0]; l.WayIn != "LM10" || l.Differs || agrees.Mark != "" || agrees.Line != "Entered from LM10." {
		t.Errorf("lane in the map's order: %+v line %q mark %q", l, agrees.Line, agrees.Mark)
	}

	reversed := s.ReadGroup(Group{Lanes: []Lane{{ID: 9, Name: "LANE-T", Slots: back}}})
	if !reversed.Lanes[0].Differs || reversed.Mark != MarkDiffers {
		t.Errorf("lane stored back to front: %+v mark %q, want differs", reversed.Lanes[0], reversed.Mark)
	}
	if !strings.Contains(reversed.Line, "another order, front ROW_1") {
		t.Errorf("differs line = %q", reversed.Line)
	}

	unread := s.ReadGroup(Group{Lanes: []Lane{{ID: 5, Name: "LANE-G", Slots: []Slot{{7, "GHOST_1"}}}}})
	if l := unread.Lanes[0]; l.Differs || l.WayIn != "" || unread.Mark != "" {
		t.Errorf("a lane the map cannot read: %+v mark %q, want not checked and no mark", l, unread.Mark)
	}

	none := New(nil, nil).ReadGroup(Group{Direct: row})
	if none.Synced || none.Suggest != nil || none.Line != "Sync the map to check the layout." {
		t.Errorf("no scene: %+v", none)
	}
}

// TestReadGroup_MarksAWaitingSpotWithNoRouteToTheWayIn: SYN-SIDE as it stands,
// its lane SIDE_B then SIDE_A behind LM41 and LM50 its waiting spot. LM41's
// rows only leave it, so no route from LM50 reaches it: LM50 is marked, and
// nothing is refused. SYN-ROW's spots drive to LM10 and are not.
func TestReadGroup_MarksAWaitingSpotWithNoRouteToTheWayIn(t *testing.T) {
	t.Parallel()
	s := fixture()
	sideLane := []Lane{{ID: 8, Name: "SYN-SIDE-L1", Slots: []Slot{{2, "SIDE_B"}, {1, "SIDE_A"}}}}
	side := s.ReadGroup(Group{Lanes: sideLane, WaitPoints: []string{"LM50"}})
	if side.Lanes[0].WayIn != "LM41" || !reflect.DeepEqual(side.SpotsNoRoute, []string{"LM50"}) || side.Mark != MarkSpotNoRoute {
		t.Errorf("SYN-SIDE: way in %q no route %v mark %q, want LM41 [LM50] %q",
			side.Lanes[0].WayIn, side.SpotsNoRoute, side.Mark, MarkSpotNoRoute)
	}
	if refused := s.Check(side.Mouths(), []string{"LM50"}); len(refused) != 0 {
		t.Errorf("SYN-SIDE: LM50 refused %v; it is marked, not refused", refused)
	}
	rowLane := []Lane{{ID: 9, Name: "SYN-ROW-L1", Slots: []Slot{{1, "ROW_1"}, {2, "ROW_2"}, {3, "ROW_3"}, {4, "ROW_4"}}}}
	if row := s.ReadGroup(Group{Lanes: rowLane, WaitPoints: []string{"LM20", "LM40"}}); len(row.SpotsNoRoute) != 0 || row.Mark != "" {
		t.Errorf("SYN-ROW: no route %v mark %q, want none", row.SpotsNoRoute, row.Mark)
	}
	gone := s.ReadGroup(Group{Lanes: sideLane, WaitPoints: []string{"GONE"}})
	if len(gone.SpotsNoRoute) != 0 || !reflect.DeepEqual(gone.SpotsMissing, []string{"GONE"}) {
		t.Errorf("a spot the scene does not hold: no route %v missing %v, want it missing only", gone.SpotsNoRoute, gone.SpotsMissing)
	}
	unread := s.ReadGroup(Group{Lanes: []Lane{{ID: 5, Name: "LANE-G", Slots: []Slot{{7, "GHOST_1"}}}}, WaitPoints: []string{"LM50"}})
	if len(unread.SpotsNoRoute) != 0 {
		t.Errorf("a lane the map cannot read has no way in to check against; got %v", unread.SpotsNoRoute)
	}
	if none := New(nil, nil).ReadGroup(Group{Lanes: sideLane, WaitPoints: []string{"LM50"}}); none.SpotsNoRoute == nil {
		t.Error("no scene: spots_no_route is nil, want [] on the wire")
	}
}

// TestMark_TheWorstWins: a stored waiting spot the scene does not hold outranks
// one with no route to a way in, which outranks a lane the map disagrees with,
// which outranks a flat row.
func TestMark_TheWorstWins(t *testing.T) {
	t.Parallel()
	s := fixture()
	back := []Slot{{4, "ROW_4"}, {3, "ROW_3"}, {2, "ROW_2"}, {1, "ROW_1"}}
	g := Group{Lanes: []Lane{{ID: 9, Name: "LANE-T", Slots: back}}, WaitPoints: []string{"LM20", "GONE"}}
	m := s.ReadGroup(g)
	if m.Mark != MarkSpotMissing || !reflect.DeepEqual(m.SpotsMissing, []string{"GONE"}) {
		t.Errorf("mark %q missing %v, want spot-missing [GONE]", m.Mark, m.SpotsMissing)
	}
	g.WaitPoints = []string{"LM20"}
	if m := s.ReadGroup(g); m.Mark != MarkDiffers {
		t.Errorf("mark %q, want differs", m.Mark)
	}
	if m := (GroupMap{SpotsMissing: []string{"GONE"}, SpotsNoRoute: []string{"LM50"}}); m.mark() != MarkSpotMissing {
		t.Errorf("mark %q, want a spot not on the map over one with no route", m.mark())
	}
	if m := (GroupMap{SpotsNoRoute: []string{"LM50"}, Lanes: []LaneMap{{LaneID: 1, Differs: true}}}); m.mark() != MarkSpotNoRoute {
		t.Errorf("mark %q, want a spot with no route over a lane that differs", m.mark())
	}
	if m := (GroupMap{Suggest: &Suggest{}, Lanes: []LaneMap{{LaneID: 1}}}); m.mark() != "" {
		t.Errorf("a group with a lane is never marked row; got %q", m.mark())
	}
}

// TestMark_EveryKindHasACardBadge: every mark Core can send a group card (each
// value GroupMap.mark returns, but "") has a badge in the card's table,
// MAP_MARKS in www/static/pages/nodes-supermarket.js. A mark with none would
// draw no badge: the card would say nothing. The marks are read from mark's
// own returns, so a new one is seen without being listed here.
func TestMark_EveryKindHasACardBadge(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	unquote := func(lit *ast.BasicLit) string {
		v, err := strconv.Unquote(lit.Value)
		return testutil.Must(t, v, err, "unquote "+lit.Value)
	}
	consts := map[string]string{}
	var mark *ast.FuncDecl
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			switch d := d.(type) {
			case *ast.GenDecl:
				for _, sp := range d.Specs {
					vs, ok := sp.(*ast.ValueSpec)
					for i := 0; ok && d.Tok == token.CONST && i < len(vs.Names) && i < len(vs.Values); i++ {
						if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							consts[vs.Names[i].Name] = unquote(lit)
						}
					}
				}
			case *ast.FuncDecl:
				if d.Name.Name == "mark" && d.Recv != nil {
					mark = d
				}
			}
		}
	}
	if mark == nil {
		t.Fatal("no GroupMap.mark in scenerow: point this test at what makes a group card's mark")
	}
	var marks []string
	ast.Inspect(mark.Body, func(n ast.Node) bool {
		ret, ok := n.(*ast.ReturnStmt)
		for i := 0; ok && i < len(ret.Results); i++ {
			switch e := ret.Results[i].(type) {
			case *ast.Ident:
				if v, known := consts[e.Name]; known {
					marks = append(marks, v)
				} else {
					t.Errorf("mark returns %s, no string constant of scenerow: return a Mark constant", e.Name)
				}
			case *ast.BasicLit:
				marks = append(marks, unquote(e))
			default:
				t.Errorf("mark returns %s, which this test cannot read: return a Mark constant", types.ExprString(e))
			}
		}
		return true
	})
	js, err := os.ReadFile(filepath.Join("..", "www", "static", "pages", "nodes-supermarket.js"))
	if err != nil {
		t.Fatalf("read the card's badges: %v; if they moved, point this test at them", err)
	}
	table := regexp.MustCompile(`(?s)var MAP_MARKS = \{(.*?)\n\};`).FindSubmatch(js)
	if table == nil {
		t.Fatal("no MAP_MARKS table in nodes-supermarket.js; if the card's badges moved, point this test at them")
	}
	badges := map[string]bool{}
	for _, k := range regexp.MustCompile(`'([a-z-]+)'\s*:`).FindAllSubmatch(table[1], -1) {
		badges[string(k[1])] = true
	}
	if len(marks) < 2 || len(badges) == 0 {
		t.Fatalf("read %d marks and %d badges: the reading has drifted from the code, and checks nothing", len(marks), len(badges))
	}
	for _, m := range marks {
		if m != "" && !badges[m] {
			t.Errorf("Core can send a group card the mark %q (GroupMap.mark), but MAP_MARKS in "+
				"www/static/pages/nodes-supermarket.js has no badge for it: add one, or the card says nothing", m)
		}
	}
}

// TestNew_LargestComponentIsTheRoad: the core the closing rule reaches for is
// the fixture's road, not a one-way stub.
func TestNew_LargestComponentIsTheRoad(t *testing.T) {
	t.Parallel()
	s := fixture()
	core := s.core[scenerowtest.Area]
	for _, v := range []string{"LM10", "LM20", "LM30", "LM40", "LM50", "LM60"} {
		if !core[v] {
			t.Errorf("%s not in the largest strongly connected set %v", v, core)
		}
	}
	if core["LM41"] || core["AP44"] {
		t.Error("a one-way stub is in the largest strongly connected set")
	}
}

// TestGroups_TheNodeListAsTheMapReadsIt: a group's lanes come front to back
// (a slot with no depth last), its direct slots are its physical children, and
// Marks gives a card its word only where one applies.
func TestGroups_TheNodeListAsTheMapReadsIt(t *testing.T) {
	t.Parallel()
	id := func(v int64) *int64 { return &v }
	depth := func(v int) *int { return &v }
	all := []*domain.Node{
		{ID: 1, Name: "G-FLAT", NodeTypeCode: protocol.NodeClassNGRP, IsSynthetic: true},
		{ID: 2, Name: "ROW_2", ParentID: id(1)},
		{ID: 3, Name: "ROW_1", ParentID: id(1)},
		{ID: 4, Name: "ROW_3", ParentID: id(1)},
		{ID: 5, Name: "ROW_4", ParentID: id(1)},
		{ID: 10, Name: "G-LANE", NodeTypeCode: protocol.NodeClassNGRP, IsSynthetic: true},
		{ID: 11, Name: "G-LANE-L1", NodeTypeCode: protocol.NodeClassLANE, IsSynthetic: true, ParentID: id(10)},
		{ID: 12, Name: "SEP_2", ParentID: id(11)},
		{ID: 13, Name: "SEP_1", ParentID: id(11), Depth: depth(1)},
		{ID: 20, Name: "G-OK", NodeTypeCode: protocol.NodeClassNGRP, IsSynthetic: true},
	}
	groups := Groups(all, map[int64][]string{10: {"LM20"}, 20: {"GONE"}})
	if l := groups[10].Lanes; len(l) != 1 || !reflect.DeepEqual(names(l[0].Slots), []string{"SEP_1", "SEP_2"}) {
		t.Errorf("lane slots = %+v, want SEP_1 (depth 1) then SEP_2 (no depth)", l)
	}
	if d := names(groups[1].Direct); !reflect.DeepEqual(d, []string{"ROW_2", "ROW_1", "ROW_3", "ROW_4"}) {
		t.Errorf("direct = %v, want the physical children by id", d)
	}
	marks := fixture().Marks(groups)
	want := map[int64]string{1: MarkRow, 10: MarkDiffers, 20: MarkSpotMissing}
	if !reflect.DeepEqual(marks, want) {
		t.Errorf("marks = %v, want %v", marks, want)
	}
	if m := New(nil, nil).Marks(groups); len(m) != 0 {
		t.Errorf("no scene synced: marks = %v, want none", m)
	}
}

// TestOneLane_IsThePopUpsOneLane: OneLane, which the resolver asks of a group's
// children, gives the pop-up's answer over the same group. The pop-up's oneLane
// (www/static/pages/nodes-group.js) is one lane and no direct slot of the read
// GroupSetup draws from Groups; each fixture is asked both ways. A disabled
// direct slot still counts, a group inside the group does not, and a group
// whose lane is disabled is still one lane.
func TestOneLane_IsThePopUpsOneLane(t *testing.T) {
	t.Parallel()
	js, err := os.ReadFile(filepath.Join("..", "www", "static", "pages", "nodes-group.js"))
	if err != nil {
		t.Fatalf("read the pop-up: %v; if it moved, point this test at it", err)
	}
	const popUp = "function oneLane(layout) { return layout.lanes.length === 1 && layout.direct.length === 0; }"
	if !strings.Contains(string(js), popUp) {
		t.Fatalf("nodes-group.js no longer says %q: change OneLane (group.go) to the pop-up's new rule, "+
			"and this test's fixtures with it", popUp)
	}
	id := func(v int64) *int64 { return &v }
	lane := func(n int64) *domain.Node {
		return &domain.Node{ID: n, Name: "L", NodeTypeCode: protocol.NodeClassLANE, IsSynthetic: true, ParentID: id(1),
			Enabled: true}
	}
	slot := func(n int64, on bool) *domain.Node {
		return &domain.Node{ID: n, Name: "S", ParentID: id(1), Enabled: on}
	}
	inner := &domain.Node{ID: 9, Name: "G-IN", NodeTypeCode: protocol.NodeClassNGRP, IsSynthetic: true, ParentID: id(1)}
	off := lane(2)
	off.Enabled = false
	for _, c := range []struct {
		name     string
		children []*domain.Node
		want     bool
	}{
		{"one lane", []*domain.Node{lane(2)}, true},
		{"one disabled lane", []*domain.Node{off}, true},
		{"one lane and a group inside", []*domain.Node{lane(2), inner}, true},
		{"one lane and a direct slot", []*domain.Node{lane(2), slot(3, true)}, false},
		{"one lane and a disabled direct slot", []*domain.Node{lane(2), slot(3, false)}, false},
		{"two lanes", []*domain.Node{lane(2), lane(3)}, false},
		{"direct slots only", []*domain.Node{slot(3, true)}, false},
		{"nothing", nil, false},
	} {
		grp := &domain.Node{ID: 1, Name: "G", NodeTypeCode: protocol.NodeClassNGRP, IsSynthetic: true}
		read := Groups(append([]*domain.Node{grp}, c.children...), nil)[1]
		popUpSays := len(read.Lanes) == 1 && len(read.Direct) == 0
		if got := OneLane(c.children); got != c.want || popUpSays != c.want {
			t.Errorf("%s: OneLane = %v, the pop-up's oneLane over Groups = %v, want %v", c.name, got, popUpSays, c.want)
		}
	}
}
