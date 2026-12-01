package service

import (
	"context"
	"slices"
	"testing"

	"shingo/protocol/testutil"
	"shingo/shared/scenefixtures"
	"shingoedge/domain"
	"shingoedge/internal/testdb"
	"shingoedge/store/processes"
)

// station_composer_palette_test.go — the part set on the composer block.
//
// TWO RULES, AND THE SECOND IS THE BUDGET. The palette must reach both
// composer reads, because a part picker with nothing in it is the bug this
// work exists to fix; and it must NOT reach the poll, because the poll is 22 kB
// on a Pi at 500 ms a board and a part set is a list that grows with the plant.
// composer_budget_pins_test.go holds the second one as a byte number; this
// holds it as the field itself, which is the thing that would move.

func TestComposerPalette_ReachesBothComposerReadsAndNotThePoll(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, scenefixtures.A(), "Press A1")
	svc := NewStationService(db)

	testutil.MustNoErr(t, db.ReplaceProcessPayloads(seeded.ProcessID, []string{"TYPED-PART"}), "ReplaceProcessPayloads")

	station, err := svc.ComposerForStation(seeded.Stations["screen-a4"])
	testutil.MustNoErr(t, err, "ComposerForStation")
	// The station reads it as part rows: code, name, CATID.
	if !slices.Contains(partRowCodes(station.PartRows), "TYPED-PART") {
		t.Errorf("the station's composer read carries part rows %v, without the typed part — "+
			"the HMI's part list offers this and nothing else", station.PartRows)
	}

	desktop, err := svc.ComposerForProcess(seeded.ProcessID)
	testutil.MustNoErr(t, err, "ComposerForProcess")
	if !slices.Contains(desktop.Palette, "TYPED-PART") {
		t.Errorf("the desktop's composer read carries palette %v, without the typed part", desktop.Palette)
	}

	// The poll, asked through BuildView, not buildComposerData: the palette
	// sits below the picker's return, and only the real poll shows what a
	// board receives if a caller passed the wrong scope.
	stationID := int64(0)
	for _, id := range seeded.Stations {
		if stationID == 0 || id < stationID {
			stationID = id
		}
	}
	view, err := svc.BuildView(context.Background(), stationID)
	testutil.MustNoErr(t, err, "BuildView")
	if view.Composer == nil {
		t.Fatal("the poll carries no composer block at all")
	}
	if view.Composer.Palette != nil {
		t.Errorf("the poll carries a palette of %d parts; it belongs to the composer's own read",
			len(view.Composer.Palette))
	}
}

// TestComposerPalette_CostsTheStationReadOneQuery: the palette is one union
// read, whatever the size of the part set.
func TestComposerPalette_CostsTheStationReadOneQuery(t *testing.T) {
	fx := seedBudgetFixture(t)

	fx.counter.Reset()
	before, err := fx.svc.ComposerForStation(fx.processID)
	testutil.MustNoErr(t, err, "ComposerForStation")
	baseline := fx.counter.Count()
	if before.PartRows == nil {
		t.Fatal("the station's composer read carries no part rows at all")
	}

	// Ten typed rows, and the read must cost exactly what it cost with none.
	codes := make([]string, 0, 10)
	for i := range 10 {
		codes = append(codes, "PALETTE-PART-"+string(rune('A'+i)))
	}
	testutil.MustNoErr(t, fx.db.ReplaceProcessPayloads(fx.processID, codes), "ReplaceProcessPayloads")
	fx.counter.Reset()
	if _, err := fx.svc.ComposerForStation(fx.processID); err != nil {
		t.Fatalf("ComposerForStation: %v", err)
	}
	if n := fx.counter.Count(); n != baseline {
		t.Errorf("the station's composer read issues %d queries with 10 typed parts and %d with none — "+
			"the palette is constant in the size of the part set or it is not one read", n, baseline)
	}
}

// TestComposerStyleFields_TheDerivableOnesRideOnlyThePickerScope:
// ComposerStyle.Nodes and .Parts are already in Claims on any scope that
// carries Claims, so only the picker scope (no Claims) carries them; the
// composer scopes' readers derive them (composer-model's styleFacts).
func TestComposerStyleFields_TheDerivableOnesRideOnlyThePickerScope(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, scenefixtures.A(), "Press A1")
	svc := NewStationService(db)
	styles, err := db.ListStylesByProcess(seeded.ProcessID)
	testutil.MustNoErr(t, err, "ListStylesByProcess")
	claims := svc.liveClaimsByStyle(seeded.ProcessID)

	// THE PICKER SCOPE KEEPS THEM. It has no Claims — a board polling at
	// 500 ms must not collapse forty styles' claims into cells it will not
	// draw — so its rows would have nothing to build a flow summary from.
	picker := svc.buildComposerData(seeded.ProcessID, styles, claims, composerPicker, nil)
	withSummary := 0
	for _, s := range picker.Styles {
		if s.ClaimCount == 0 {
			continue
		}
		if len(s.Nodes) == 0 || len(s.Parts) == 0 {
			t.Errorf("picker row %q has claim_count %d and nodes=%d parts=%d; the summary and the "+
				"set-up chips are built from these and the poll carries no cells",
				s.Name, s.ClaimCount, len(s.Nodes), len(s.Parts))
		}
		withSummary++
	}
	if withSummary == 0 {
		t.Fatal("the fixture seeded no style with claims; this test proves nothing")
	}

	// The station scope carries neither: it edits no flow, and reads parts
	// off the picker block and its own part rows.
	station := svc.buildComposerData(seeded.ProcessID, styles, claims, composerStation,
		func() []processes.Node { return nil })
	for _, s := range station.Styles {
		if len(s.Claims) != 0 || s.Nodes != nil || s.Parts != nil {
			t.Errorf("station scope: style %q carries cells=%d nodes=%v parts=%v", s.Name, len(s.Claims), s.Nodes, s.Parts)
		}
	}

	// AND THE DESKTOP DROPS THEM, because it carries Claims.
	for _, tc := range []struct {
		name  string
		scope composerScope
	}{{"desktop", composerDesktop}} {
		block := svc.buildComposerData(seeded.ProcessID, styles, claims, tc.scope,
			func() []processes.Node { return nil })
		carried := 0
		for _, s := range block.Styles {
			if len(s.Claims) == 0 {
				continue
			}
			carried++
			if s.Nodes != nil || s.Parts != nil {
				t.Errorf("%s scope: style %q carries nodes=%v parts=%v beside %d cells that already "+
					"say both", tc.name, s.Name, s.Nodes, s.Parts, len(s.Claims))
			}
		}
		if carried == 0 {
			t.Errorf("%s scope: no style carried cells, so the drop is untested", tc.name)
		}
	}
}

func partRowCodes(rows []domain.ComposerPartRow) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Code)
	}
	return out
}
