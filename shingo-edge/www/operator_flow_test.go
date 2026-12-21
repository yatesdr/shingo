package www

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"shingo/protocol/testutil"
	"shingo/shared/scenefixtures"
	"shingoedge/domain"
	"shingoedge/internal/testdb"
	"shingoedge/service"
)

// TestOperatorFlowRendersAWholePlantCell builds three station views over
// plant A — S003 (two index pairs), S007 (two staging moves) and S003 with no
// scene cached (the schematic) — through the same BuildView the HMI calls,
// writes them out, and hands them to the Node test that renders
// operator-flow.js's picture and checks what is drawn. The Go side owns the
// data so the JS cannot be right against a shape the server never produces.
func TestOperatorFlowRendersAWholePlantCell(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; skipping cell picture render test")
	}
	fx := scenefixtures.A()
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, fx, "Press A1")
	stationID := seeded.Stations["screen-a4"]
	svc := service.NewStationService(db)
	svc.SetPartCarriers(testdb.PartCarriersOf(fx))
	svc.SetCoreNodeGroupResolver(func() map[string][]string { return testdb.GroupsOf(fx) })
	geom := testdb.SceneGeometryOf(fx)

	dir := t.TempDir()
	write := func(name, styleName string, g *domain.SceneGeometry) string {
		t.Helper()
		styleID, ok := seeded.Styles[styleName]
		if !ok {
			t.Fatalf("style %q not seeded", styleName)
		}
		testutil.MustNoErr(t, db.SetActiveStyle(seeded.ProcessID, &styleID), "set active style")
		svc.SetSceneGeometryResolver(func() *domain.SceneGeometry { return g })
		view, err := svc.BuildView(context.Background(), stationID)
		if err != nil {
			t.Fatalf("BuildView %s: %v", name, err)
		}
		// The picture is fetched and attached as the page does it: the view
		// carries a cell version and no picture, and operator.js fetches
		// .../cell when the version stops matching and hangs the answer on
		// `view.cell`, the shape every renderer reads, so the JS gets the view
		// a browser has.
		pic, err := svc.CellPictureForStation(stationID)
		if err != nil {
			t.Fatalf("CellPictureForStation %s: %v", name, err)
		}
		raw, err := json.Marshal(struct {
			*domain.OperatorStationView
			Cell *domain.CellPicture `json:"cell,omitempty"`
		}{OperatorStationView: view, Cell: pic})
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		p := filepath.Join(dir, name+".json")
		if err := os.WriteFile(p, raw, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return p
	}
	style7 := write("style7", "PART SYN-A-S003", geom)
	style11 := write("style11", "PART SYN-A-S007", geom)
	schematic := write("schematic", "PART SYN-A-S003", nil)

	script := filepath.Join("testdata", "static", "operator-station", "operator-flow.test.js")
	out, err := exec.Command(nodePath, script, style7, style11, schematic).CombinedOutput()
	if err != nil {
		t.Fatalf("operator-flow render test failed:\n%s\nerror: %v", out, err)
	}
	t.Logf("operator-flow: %s", out)
}
