// Package scenerowtest is a synthetic fleet scene with edges, one area, built
// so every shape scenerow reads stands in it once. The scenerow tests read it
// as rows, and the www tests store it (scene_points, scene_edges) to drive the
// layout and waiting-spot doors over the same geometry. Names and places are
// made up; none is a plant's.
//
//	ROW    LM10 at the mouth, ROW_1..ROW_4 behind it in one line, front to back
//	       (the way in drawn as cubics with their handles on the line)
//	SEP    SEP_1, SEP_2, each entered from its own mark
//	THRU   THRU_1..THRU_3 between LM31 and LM32, the middle one from both
//	SIDE   SIDE_A and SIDE_B in line behind LM41, SIDE_C beside SIDE_A
//	PAIR   PAIR_1 and PAIR_2 hanging off one action point
//	SHARE  SHARE_1 on an action point that also carries OTHER_9
//	GHOST  GHOST_1, which the scene has no bin location for
//
// The road: LM10 leads to LM20 and LM30, which ring round LM40, LM50 and
// LM60 and back, so LM10 has two ways out.
package scenerowtest

import "shingocore/domain"

// Area is the fixture's one area.
const Area = "AREA-T"

type pt struct {
	name, class, ap string
	x, y            float64
}

var points = []pt{
	{"LM10", "LocationMark", "", 0, 0},
	{"LM20", "LocationMark", "", 0, 2},
	{"LM30", "LocationMark", "", 3, 0},
	{"LM40", "LocationMark", "", 3, 2},
	{"LM50", "LocationMark", "", 6, 2},
	{"LM60", "LocationMark", "", 6, 0},
	{"AP11", "ActionPoint", "", 0, -1},
	{"AP12", "ActionPoint", "", 0, -2},
	{"AP13", "ActionPoint", "", 0, -3},
	{"AP14", "ActionPoint", "", 0, -4},
	{"ROW_1", "GeneralLocation", "AP11", 0.6, -1},
	{"ROW_2", "GeneralLocation", "AP12", 0.6, -2},
	{"ROW_3", "GeneralLocation", "AP13", 0.6, -3},
	{"ROW_4", "GeneralLocation", "AP14", 0.6, -4},

	{"LM21", "LocationMark", "", 10, 1},
	{"LM22", "LocationMark", "", 12, 1},
	{"AP21", "ActionPoint", "", 10, 0},
	{"AP22", "ActionPoint", "", 12, 0},
	{"SEP_1", "GeneralLocation", "AP21", 10, -0.6},
	{"SEP_2", "GeneralLocation", "AP22", 12, -0.6},

	{"LM31", "LocationMark", "", 20, 0},
	{"LM32", "LocationMark", "", 20, -4},
	{"AP31", "ActionPoint", "", 20, -1},
	{"AP32", "ActionPoint", "", 20, -2},
	{"AP33", "ActionPoint", "", 20, -3},
	{"THRU_1", "GeneralLocation", "AP31", 20.6, -1},
	{"THRU_2", "GeneralLocation", "AP32", 20.6, -2},
	{"THRU_3", "GeneralLocation", "AP33", 20.6, -3},

	{"LM41", "LocationMark", "", 30, 0},
	{"AP43", "ActionPoint", "", 30, -1},
	{"AP44", "ActionPoint", "", 30, -2},
	{"AP45", "ActionPoint", "", 31, -1},
	{"SIDE_A", "GeneralLocation", "AP43", 29.4, -1},
	{"SIDE_B", "GeneralLocation", "AP44", 29.4, -2},
	{"SIDE_C", "GeneralLocation", "AP45", 31.6, -1},

	{"LM51", "LocationMark", "", 40, 1},
	{"AP51", "ActionPoint", "", 40, 0},
	{"PAIR_1", "GeneralLocation", "AP51", 39.6, -0.5},
	{"PAIR_2", "GeneralLocation", "AP51", 40.4, -0.5},

	{"LM61", "LocationMark", "", 50, 1},
	{"AP61", "ActionPoint", "", 50, 0},
	{"SHARE_1", "GeneralLocation", "AP61", 50, -0.6},
	{"OTHER_9", "GeneralLocation", "AP61", 54, -3},
}

type edge struct {
	from, to string
	curved   bool
}

var edges = []edge{
	// The row: a way in and a way out between LM10 and each slot's point.
	{"LM10", "AP11", true}, {"AP11", "LM10", true},
	{"LM10", "AP12", true}, {"AP12", "LM10", true},
	{"LM10", "AP13", true}, {"AP13", "LM10", true},
	{"LM10", "AP14", true}, {"AP14", "LM10", true},
	// The road.
	{"LM10", "LM20", false}, {"LM20", "LM10", false},
	{"LM10", "LM30", false}, {"LM30", "LM10", false},
	{"LM20", "LM40", false}, {"LM40", "LM20", false},
	{"LM30", "LM60", false}, {"LM60", "LM30", false},
	{"LM40", "LM50", false}, {"LM50", "LM40", false},
	{"LM50", "LM60", false}, {"LM60", "LM50", false},
	// SEP, each slot from its own mark, the marks on the road.
	{"LM21", "AP21", false}, {"AP21", "LM21", false},
	{"LM22", "AP22", false}, {"AP22", "LM22", false},
	{"LM21", "LM22", false}, {"LM22", "LM21", false},
	{"LM60", "LM21", false}, {"LM21", "LM60", false},
	// THRU: in from both ends, the middle slot from either.
	{"LM31", "AP31", false}, {"LM31", "AP32", false},
	{"LM32", "AP32", false}, {"LM32", "AP33", false},
	// SIDE: SIDE_B behind SIDE_A, SIDE_C beside it.
	{"LM41", "AP43", false}, {"LM41", "AP44", false}, {"LM41", "AP45", false},
	// PAIR and SHARE.
	{"LM51", "AP51", false}, {"LM61", "AP61", false},
}

// Points is the fixture's scene points, fresh on each call.
func Points() []*domain.ScenePoint {
	out := make([]*domain.ScenePoint, 0, len(points))
	for _, p := range points {
		out = append(out, &domain.ScenePoint{
			AreaName: Area, InstanceName: p.name, ClassName: p.class, PointName: p.ap,
			PosX: p.x, PosY: p.y, PropertiesJSON: "{}",
		})
	}
	return out
}

// Edges is the fixture's scene edges, fresh on each call. A curved one carries
// handles a third and two thirds of the way along its chord, so it is drawn
// straight and measured as a cubic.
func Edges() []*domain.SceneEdge {
	at := map[string][2]float64{}
	for _, p := range points {
		at[p.name] = [2]float64{p.x, p.y}
	}
	out := make([]*domain.SceneEdge, 0, len(edges))
	for _, e := range edges {
		a, b := at[e.from], at[e.to]
		se := &domain.SceneEdge{
			AreaName: Area, InstanceName: e.from + "-" + e.to, ClassName: "StraightPath",
			FromName: e.from, ToName: e.to, FromX: a[0], FromY: a[1], ToX: b[0], ToY: b[1],
		}
		if e.curved {
			se.ClassName = "DegenerateBezier"
			c1x, c1y := a[0]+(b[0]-a[0])/3, a[1]+(b[1]-a[1])/3
			c2x, c2y := a[0]+2*(b[0]-a[0])/3, a[1]+2*(b[1]-a[1])/3
			se.Ctrl1X, se.Ctrl1Y, se.Ctrl2X, se.Ctrl2Y = &c1x, &c1y, &c2x, &c2y
		}
		out = append(out, se)
	}
	return out
}
