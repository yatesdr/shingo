package service

import (
	"context"
	"testing"

	"shingo/protocol/testutil"
	"shingo/shared/scenefixtures"
	"shingoedge/domain"
	"shingoedge/internal/testdb"
)

// TestComposerForProcess_IsTheWholePress pins the desktop's read: its picture
// is the whole process (an engineer editing a press's flow stands at none of
// its screens), and everything else is the station's builder and bytes, since
// the desktop and the HMI are one thing managed in one place.
func TestComposerForProcess_IsTheWholePress(t *testing.T) {
	fx := scenefixtures.A()
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, fx, "Press A1")
	svc := NewStationService(db)
	svc.SetPartCarriers(testdb.PartCarriersOf(fx))
	svc.SetCoreNodeGroupResolver(func() map[string][]string { return testdb.GroupsOf(fx) })
	geom := testdb.SceneGeometryOf(fx)
	svc.SetSceneGeometryResolver(func() *domain.SceneGeometry { return geom })
	eleven := seeded.Styles["PART SYN-A-S007"]
	testutil.MustNoErr(t, db.SetActiveStyle(seeded.ProcessID, &eleven), "set active style")

	got, err := svc.ComposerForProcess(seeded.ProcessID)
	testutil.MustNoErr(t, err, "ComposerForProcess")
	if got == nil {
		t.Fatal("no composer data for the process")
	}

	// THE PICTURE IS THE WHOLE PRESS. The station view's picture carries the
	// positions bound to that station plus whatever the running style pairs
	// with; the desktop's carries every live position of the process, because
	// the engineer's table has a row for each of them and "+ Add a position"
	// offers the free ones.
	if got.Cell == nil {
		t.Fatal("composer.cell is nil — the desktop has no picture to draw")
	}
	names := map[string]bool{}
	for _, p := range got.Cell.Positions {
		names[p.CoreNodeName] = true
	}
	for _, want := range []string{"PLN_01", "PLN_02", "PLN_03", "PLN_04", "PLN_05", "PLN_06"} {
		if !names[want] {
			t.Errorf("position %s is missing from the desktop's picture (got %v)", want, keysOf(names))
		}
	}

	// AND IT IS THE SAME BUILDER. Everything the station gets, the desktop
	// gets: same styles, same claim counts, same routing set, same scene.
	station, err := svc.BuildView(context.Background(), seeded.Stations["screen-a4"])
	testutil.MustNoErr(t, err, "BuildView")
	if station.Composer == nil {
		t.Fatal("the station view lost its composer block")
	}
	if len(got.Styles) != len(station.Composer.Styles) {
		t.Errorf("desktop sees %d styles, the station sees %d — one builder, one answer",
			len(got.Styles), len(station.Composer.Styles))
	}
	if len(got.Routing) != len(station.Composer.Routing) {
		t.Errorf("desktop sees %d routing rows, the station sees %d",
			len(got.Routing), len(station.Composer.Routing))
	}
	for i := range got.Styles {
		a, b := got.Styles[i], station.Composer.Styles[i]
		if a.ID != b.ID || a.ClaimCount != b.ClaimCount {
			t.Errorf("style %d differs between the two reads: desktop %+v, station %+v", i, a, b)
		}
	}
}

// TestComposerForProcess_CarriesAdvancedAndTheStationDoesNot: the desktop's
// Advanced modal opens on what the row holds, so its blocks ride the desktop's
// read; the station has no such modal and carries none.
func TestComposerForProcess_CarriesAdvancedAndTheStationDoesNot(t *testing.T) {
	fx := scenefixtures.A()
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, fx, "Press A1")
	svc := NewStationService(db)
	svc.SetPartCarriers(testdb.PartCarriersOf(fx))
	svc.SetCoreNodeGroupResolver(func() map[string][]string { return testdb.GroupsOf(fx) })

	got, err := svc.ComposerForProcess(seeded.ProcessID)
	testutil.MustNoErr(t, err, "ComposerForProcess")
	withClaims, withAdvanced := 0, 0
	for _, st := range got.Styles {
		if st.ClaimCount == 0 {
			if len(st.Advanced) != 0 {
				t.Errorf("style %q has no claims but carries %d advanced rows", st.Name, len(st.Advanced))
			}
			continue
		}
		withClaims++
		if len(st.Advanced) != st.ClaimCount {
			t.Errorf("style %q: %d advanced rows for %d claims — the modal has a position it cannot open",
				st.Name, len(st.Advanced), st.ClaimCount)
			continue
		}
		withAdvanced++
		// Keyed by position, and every cell has one.
		for _, cell := range st.Claims {
			if _, ok := st.Advanced[cell.CoreNodeName]; !ok {
				t.Errorf("style %q: no advanced row for position %s", st.Name, cell.CoreNodeName)
			}
			// The cell itself stays silent about them — a cell is what a save
			// sends back, and a save speaks Advanced only when the engineer
			// opened the modal.
			if cell.Advanced != nil {
				t.Errorf("style %q position %s: Collapse filled the cell's Advanced", st.Name, cell.CoreNodeName)
			}
		}
	}
	if withClaims == 0 || withAdvanced != withClaims {
		t.Fatalf("%d styles with claims, %d with advanced — the fixture proves nothing", withClaims, withAdvanced)
	}

	station, err := svc.BuildView(context.Background(), seeded.Stations["screen-a4"])
	testutil.MustNoErr(t, err, "BuildView")
	for _, st := range station.Composer.Styles {
		if len(st.Advanced) != 0 {
			t.Errorf("the station view carries %d advanced rows for style %q; it has no modal to draw them in",
				len(st.Advanced), st.Name)
		}
	}
}

// TestComposerForProcess_CarriesTheMapAndTheStationDoesNot: the desktop's
// key-route picker walks the plant (composer-model.js viaWaypoints), so its
// read carries the geometry cache whole; the station's composer reads carry
// none (its robot panel has its own door, GET
// /api/operator-stations/{id}/scene).
func TestComposerForProcess_CarriesTheMapAndTheStationDoesNot(t *testing.T) {
	fx := scenefixtures.A()
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, fx, "Press A1")
	svc := NewStationService(db)
	svc.SetPartCarriers(testdb.PartCarriersOf(fx))
	svc.SetCoreNodeGroupResolver(func() map[string][]string { return testdb.GroupsOf(fx) })
	geom := testdb.SceneGeometryOf(fx)
	svc.SetSceneGeometryResolver(func() *domain.SceneGeometry { return geom })

	got, err := svc.ComposerForProcess(seeded.ProcessID)
	testutil.MustNoErr(t, err, "ComposerForProcess")
	if got.Map == nil {
		t.Fatal("the desktop read carries no map — the key-route picker has no network to walk")
	}
	if len(got.Map.Points) != len(geom.Points) || len(got.Map.Edges) != len(geom.Edges) {
		t.Errorf("map is %d points / %d edges, cache is %d / %d — the route model walks the plant, not a subgraph",
			len(got.Map.Points), len(got.Map.Edges), len(geom.Points), len(geom.Edges))
	}
	if got.Map.Revision != geom.Revision {
		t.Errorf("map revision %q, cache %q", got.Map.Revision, geom.Revision)
	}

	// THE JOIN RULE TRAVELS. A press position is the GeneralLocation of that
	// name; if the class did not come with the point, the page would have to
	// guess which of two points half a metre apart is the bin location.
	for _, want := range []string{"PLN_01", "PLN_04"} {
		p, ok := got.Map.Points[want]
		if !ok {
			t.Errorf("%s is not on the desktop's map", want)
			continue
		}
		if p.Class != "GeneralLocation" {
			t.Errorf("%s came through as class %q", want, p.Class)
		}
		x, y, placed := domain.LocateCellPosition(geom, want)
		if !placed || p.X != x || p.Y != y {
			t.Errorf("%s is at (%v,%v) on the map and (%v,%v) in the cache", want, p.X, p.Y, x, y)
		}
	}

	// A curved segment keeps all four handles or none; three describe no cubic.
	for _, e := range got.Map.Edges {
		if e.Handles != nil && len(*e.Handles) != 4 {
			t.Fatalf("edge %s→%s carries %d handles", e.From, e.To, len(*e.Handles))
		}
	}

	station, err := svc.BuildView(context.Background(), seeded.Stations["screen-a4"])
	testutil.MustNoErr(t, err, "BuildView")
	if station.Composer.Map != nil {
		t.Errorf("the station view carries the whole plant map; the robot panel takes it from /scene, never the view")
	}
	stn, err := svc.ComposerForStation(seeded.Stations["screen-a4"])
	testutil.MustNoErr(t, err, "ComposerForStation")
	if stn.Map != nil {
		t.Error("the station read carries the whole plant map; the robot panel takes it from /scene, never a composer read")
	}
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestComposerReads_FirstRunHasNoRoutingSetAndNoPresets: a press on its first
// day has no routing rows, no presets and no scene, three empty collections
// both reads carry and the JS indexes, where a nil-against-[] mistake would
// blank or break the first screen an engineer opens.
//
// It also pins the short-circuit's other half: composerPresets must not go
// looking for member counts when there are no presets to count.
func TestComposerReads_FirstRunHasNoRoutingSetAndNoPresets(t *testing.T) {
	fx := scenefixtures.A()
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, fx, "Press A1")
	svc := NewStationService(db)
	svc.SetPartCarriers(testdb.PartCarriersOf(fx))
	svc.SetCoreNodeGroupResolver(func() map[string][]string { return testdb.GroupsOf(fx) })
	// No scene resolver, no routing set, no presets: what a commissioning
	// engineer has not done yet.

	routing, err := db.ListRoutingNodes(seeded.ProcessID)
	testutil.MustNoErr(t, err, "list routing set")
	if len(routing) != 0 {
		t.Fatalf("the fixture already has %d routing rows; this test is not about a first run", len(routing))
	}

	desktop, err := svc.ComposerForProcess(seeded.ProcessID)
	testutil.MustNoErr(t, err, "ComposerForProcess on a fresh press")
	if len(desktop.Styles) == 0 {
		t.Error("a fresh press offers no styles to edit — the page has nothing to draw")
	}
	if len(desktop.Routing) != 0 {
		t.Errorf("a fresh press offers %d routing options; nobody has adopted one", len(desktop.Routing))
	}
	if len(desktop.Presets) != 0 {
		t.Errorf("a fresh press offers %d preset cards", len(desktop.Presets))
	}
	// THE MAP IS ABSENT, NOT EMPTY. With no geometry cached there is no plant
	// map, and the desktop's picture falls back to the schematic. An
	// empty-but-present Map is a network with no points in it.
	if desktop.Map != nil && len(desktop.Map.Points) == 0 {
		t.Error("a fresh press ships an empty plant map; with no geometry it should ship none")
	}

	station, err := svc.ComposerForStation(seeded.Stations["screen-a4"])
	testutil.MustNoErr(t, err, "ComposerForStation on a fresh press")
	if station.Map != nil {
		t.Error("the station's read carries a plant map")
	}
	if len(station.Presets) != 0 {
		t.Errorf("a fresh press offers the station %d preset cards", len(station.Presets))
	}

	// And the view the boards poll builds, which is the screen that is actually
	// up on the floor while the engineer is still setting the press up.
	stationID, ok := seeded.Stations["screen-a4"]
	if !ok {
		t.Fatal("the fixture seeds no station")
	}
	if _, err := svc.BuildView(context.Background(), stationID); err != nil {
		t.Fatalf("BuildView on a fresh press: %v", err)
	}
}
