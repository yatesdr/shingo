package service

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/scenefixtures"
	"shingoedge/domain"
	"shingoedge/internal/testdb"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// The tests in this file hold the composer block's contents on a plant that
// has styles (the golden's bare station holds only its presence): a picker
// row's claim count, a flow summary's modes and nodes, the set-up card's
// parts, the position panel's routing set.

// TestFlowProvenance_SaysWhereAndWhen: the set-up card's dim line says where
// and when a flow was written, and says no surface when the claims disagree
// (written from both surfaces), rather than whichever claim sorted first.
func TestFlowProvenance_SaysWhereAndWhen(t *testing.T) {
	t.Parallel()
	at := func(day int) *time.Time {
		when := time.Date(2026, 9, day, 8, 0, 0, 0, time.UTC)
		return &when
	}
	desktop := processes.NodeClaim{Source: domain.ClaimSourceAdmin, CalledBy: "admin", UpdatedAt: at(2)}
	station := processes.NodeClaim{Source: domain.ClaimSourceHMI, CalledBy: "Press 400", UpdatedAt: at(3)}

	for _, tc := range []struct {
		name             string
		claims           []processes.NodeClaim
		wantFrom, wantOn string
	}{
		{"the desktop", []processes.NodeClaim{desktop, desktop}, "the desktop", "09-02"},
		{"a station, by the name on the floor", []processes.NodeClaim{station, station}, "Press 400", "09-03"},
		{"newest wins the date", []processes.NodeClaim{{Source: domain.ClaimSourceAdmin, UpdatedAt: at(1)}, desktop}, "the desktop", "09-02"},
		{"they disagree: when, but not where", []processes.NodeClaim{desktop, station}, "", "09-03"},
		{"no flow at all", nil, "", ""},
		{"never written", []processes.NodeClaim{{Source: domain.ClaimSourceAdmin}}, "the desktop", ""},
	} {
		from, on := flowProvenance(tc.claims)
		if from != tc.wantFrom || on != tc.wantOn {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", tc.name, from, on, tc.wantFrom, tc.wantOn)
		}
	}
}

// TestComposerPresets_AStoredPresetRendersACard: a preset stored through the
// real store renders as a card in the real composer block.
//
// Scar: CreateFlowPreset stored {"cells": ...}, an object, and the card
// builder once unmarshalled it into a bare []FlowCell, so every stored preset
// failed to parse and was skipped silently: the strip drew no cards, and no
// test had stored a preset and looked for its card.
func TestComposerPresets_AStoredPresetRendersACard(t *testing.T) {
	t.Parallel()
	fx := scenefixtures.A()
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, fx, "Press A1")
	testdb.SeedRoutingSet(t, db, seeded.ProcessID, "test")
	// Named through the service, exactly as the desktop names one.
	presets := NewProcessService(db)
	view, err := presets.PresetsFor(seeded.ProcessID)
	testutil.MustNoErr(t, err, "PresetsFor")
	if _, err := presets.CreateFromCandidate(seeded.ProcessID, "Press index, two positions", view.Candidates[0].ShapeKey, "s.brown"); err != nil {
		t.Fatalf("CreateFromCandidate: %v", err)
	}

	svc := NewStationService(db)
	svc.SetPartCarriers(testdb.PartCarriersOf(fx))
	svc.SetCoreNodeGroupResolver(func() map[string][]string { return testdb.GroupsOf(fx) })
	geom := testdb.SceneGeometryOf(fx)
	svc.SetSceneGeometryResolver(func() *domain.SceneGeometry { return geom })
	data, err := svc.ComposerForProcess(seeded.ProcessID)
	testutil.MustNoErr(t, err, "ComposerForProcess")
	if len(data.Presets) != 1 {
		t.Fatalf("the composer block carries %d preset cards for one stored preset — a card the strip can draw is the whole point", len(data.Presets))
	}
	card := data.Presets[0]
	if card.Name != "Press index, two positions" || card.ID == "" {
		t.Errorf("card = %+v, want the preset's name and a key the tap can resolve", card)
	}
	if len(card.Cells) == 0 {
		t.Error("the card carries no cells, so a tap would apply nothing")
	}
	if card.Mode != "two_robot_press_index" {
		t.Errorf("card mode = %q, want two_robot_press_index for the glyph", card.Mode)
	}
	for node, cell := range card.Cells {
		if cell.PayloadCode != "" {
			t.Errorf("%s carries part %q — a preset is a shape", node, cell.PayloadCode)
		}
	}
	// The count line counts parts (presetMemberCounts): the candidate's
	// members, since naming an offered shape stamps exactly the styles that
	// run it.
	want := len(view.Candidates[0].Members)
	if want < 2 {
		t.Fatalf("the named shape has %d members; this pin needs a plural to be worth anything", want)
	}
	// The positions and the count are two fields on two lines (one line cut
	// the count off in the card's width); the name no longer carries the
	// positions. They print in the press's order, as the builder does, not a
	// lexical sort.
	nodes, err := db.ListProcessNodesByProcess(seeded.ProcessID)
	testutil.MustNoErr(t, err, "db.ListProcessNodesByProcess")
	order := make([]string, 0, len(nodes))
	for _, n := range nodes {
		order = append(order, n.CoreNodeName)
	}
	wantWhere := domain.PresetShapeNodeWord(shapeOf(t, card), order)
	if wantWhere == "" {
		t.Fatal("the card names no positions; two presets would then be one word apart with nothing to tell them apart")
	}
	if card.Where != wantWhere {
		t.Errorf("card positions line = %q, want %q", card.Where, wantWhere)
	}
	if card.Use != "used by "+strconv.Itoa(want)+" parts" {
		t.Errorf("card count line = %q, want %q", card.Use, "used by "+strconv.Itoa(want)+" parts")
	}
	// No bin word on either line (presetUse).
	for _, line := range []string{card.Where, card.Use} {
		if strings.Contains(strings.ToLower(line), "tote") {
			t.Errorf("card line = %q — the bin word is gone from every surface", line)
		}
	}
}

// shapeOf reads a card's cells back as the shape they came from, so a pin can
// ask what the card should be drawing rather than repeating the answer.
func shapeOf(t *testing.T, card domain.ComposerPreset) []domain.FlowCell {
	t.Helper()
	out := make([]domain.FlowCell, 0, len(card.Cells))
	for _, c := range card.Cells {
		out = append(out, c)
	}
	return out
}

// TestComposerPresets_AShapeNobodyRunsSaysSo: a preset named from one style's
// flow stamps nobody, so its card has no members — and it says so rather than
// saying "used by 0 parts", which reads as a broken count on a card that is
// still worth tapping.
func TestComposerPresets_AShapeNobodyRunsSaysSo(t *testing.T) {
	t.Parallel()
	fx := scenefixtures.A()
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, fx, "Press A1")
	testdb.SeedRoutingSet(t, db, seeded.ProcessID, "test")
	presets := NewProcessService(db)
	view, err := presets.PresetsFor(seeded.ProcessID)
	testutil.MustNoErr(t, err, "PresetsFor")
	styleID := view.Candidates[0].Members[0]
	if _, err := presets.CreateFromStyle(seeded.ProcessID, styleID, "Named from one flow", "s.brown"); err != nil {
		t.Fatalf("CreateFromStyle: %v", err)
	}

	svc := NewStationService(db)
	svc.SetPartCarriers(testdb.PartCarriersOf(fx))
	data, err := svc.ComposerForProcess(seeded.ProcessID)
	testutil.MustNoErr(t, err, "ComposerForProcess")
	if len(data.Presets) != 1 {
		t.Fatalf("%d cards for one preset", len(data.Presets))
	}
	// The positions are always there; a shape nobody runs says so.
	if got := data.Presets[0].Use; got != "not used yet" {
		t.Errorf("card count line = %q, want %q — naming a style's flow names a shape, "+
			"it does not declare which parts run it", got, "not used yet")
	}
	if got := data.Presets[0].Where; !strings.Contains(got, "PLN_") {
		t.Errorf("card positions line = %q, want the shape's positions on it (R5)", got)
	}
}

func TestComposerDataCarriesWhatThePickerDraws(t *testing.T) {
	fx := scenefixtures.A()
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, fx, "Press A1")
	svc := NewStationService(db)
	svc.SetPartCarriers(testdb.PartCarriersOf(fx))
	svc.SetCoreNodeGroupResolver(func() map[string][]string { return testdb.GroupsOf(fx) })
	geom := testdb.SceneGeometryOf(fx)
	svc.SetSceneGeometryResolver(func() *domain.SceneGeometry { return geom })
	// The routing set, written as an engineer would, with the gate open (the
	// only state the position panel is reachable in): testdb.SeedRoutingSet
	// writes every name the claims route through (PutRoutingNodes).
	testdb.SeedRoutingSet(t, db, seeded.ProcessID, "test")
	testutil.MustNoErr(t, db.SetFlowComposerEnabled(seeded.ProcessID, true), "open the gate")

	view, err := svc.BuildView(context.Background(), seeded.Stations["screen-a4"])
	testutil.MustNoErr(t, err, "BuildView")
	c := view.Composer
	if c == nil {
		t.Fatal("the view carries no composer block; every station gets the picker (brief R7)")
	}
	if len(c.Styles) == 0 {
		t.Fatal("composer.styles is empty — the picker would render no rows on a press with ten live styles")
	}

	// Style 7: press-index on PLN_01/PLN_04, two parts.
	var seven *domain.ComposerStyle
	for i := range c.Styles {
		if c.Styles[i].Name == "PART SYN-A-S003" {
			seven = &c.Styles[i]
		}
	}
	if seven == nil {
		t.Fatal("the press-index style is not in composer.styles")
	}
	if seven.ClaimCount != 2 {
		t.Errorf("claim_count = %d, want 2 — the verdict pill reads Build at zero", seven.ClaimCount)
	}
	if len(seven.Modes) != 1 || seven.Modes[0] != "two_robot_press_index" {
		t.Errorf("claim_modes = %v, want one press-index entry — it is the row's flow summary", seven.Modes)
	}
	if len(seven.Nodes) != 2 {
		t.Errorf("claim_nodes = %v, want the two claimed positions", seven.Nodes)
	}
	if len(seven.Parts) != 2 {
		t.Errorf("parts = %v, want two — the set-up card draws a chip each", seven.Parts)
	}
	for _, p := range seven.Parts {
		if p.Node == "" {
			t.Errorf("part %q carries no position; a placed part draws as green → node, an unplaced one amber", p.PayloadCode)
		}
	}
	// What the poll does not carry: the cells, the routing set, the preset
	// cards and the travel graph are the composer's own fetch.
	if len(seven.Claims) != 0 {
		t.Errorf("the view carries %d stored cells for one style; they belong on the composer's own read", len(seven.Claims))
	}
	if c.Routing != nil || c.Presets != nil || c.PartRows != nil {
		t.Errorf("the view carries routing=%v presets=%v part_rows=%v — all three are the composer's read",
			c.Routing != nil, c.Presets != nil, c.PartRows != nil)
	}

	// The station's composer read carries what the pick-a-part modal reads
	// (the part rows, the recipe cards, the picture) and none of an editor's.
	stn, err := svc.ComposerForStation(seeded.Stations["screen-a4"])
	testutil.MustNoErr(t, err, "ComposerForStation")
	if len(stn.PartRows) == 0 {
		t.Error("the station read carries no part rows; the modal's part list would be empty")
	}
	for _, s := range stn.Styles {
		if len(s.Claims) != 0 {
			t.Errorf("style %q rides the station read with %d cells; the station edits no flow", s.Name, len(s.Claims))
		}
	}
	if stn.Routing != nil || stn.RoutingOff != nil || stn.Palette != nil {
		t.Errorf("the station read carries routing=%v routing_off=%v palette=%v — an editor's read",
			stn.Routing != nil, stn.RoutingOff != nil, stn.Palette != nil)
	}
	if stn.Cell == nil || len(stn.Cell.Positions) == 0 {
		t.Error("the station read carries no picture; the recipe cards and Positions screen draw on it")
	}
}

// TestComposerPresets_OnlyTheLatestVersionOfANameIsACardAndItCarriesSlots: an
// enabled recipe is the newest non-archived version of its name, so naming the
// same shape twice leaves one card, the second version, and the card says how
// many parts the recipe takes.
func TestComposerPresets_OnlyTheLatestVersionOfANameIsACardAndItCarriesSlots(t *testing.T) {
	t.Parallel()
	fx := scenefixtures.A()
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, fx, "Press A1")
	testdb.SeedRoutingSet(t, db, seeded.ProcessID, "test")
	presets := NewProcessService(db)
	view, err := presets.PresetsFor(seeded.ProcessID)
	testutil.MustNoErr(t, err, "PresetsFor")
	var key string
	for _, c := range view.Candidates {
		if c.Mode == "two_robot_press_index" {
			key = c.ShapeKey
		}
	}
	if _, err := presets.CreateFromCandidate(seeded.ProcessID, "Standard", key, "s.brown"); err != nil {
		t.Fatalf("v1: %v", err)
	}
	v1, err := db.ListFlowPresets(seeded.ProcessID, false)
	if err != nil || len(v1) != 1 {
		t.Fatalf("after v1: %d presets, %v", len(v1), err)
	}
	// The same shape under the same name is version 2.
	cells, err := domain.ParsePresetShape(v1[0].FlowJSON)
	testutil.MustNoErr(t, err, "parse v1")
	second, err := presets.CreateFromCells(seeded.ProcessID, "Standard", "s.brown", cells, nil)
	testutil.MustNoErr(t, err, "v2")

	data, err := NewStationService(db).ComposerForProcess(seeded.ProcessID)
	testutil.MustNoErr(t, err, "ComposerForProcess")
	if len(data.Presets) != 1 || data.Presets[0].ID != strconv.FormatInt(second, 10) {
		t.Fatalf("cards = %+v, want one: the latest version (%d)", data.Presets, second)
	}
	if len(data.Presets[0].Slots) != 2 || domain.ProduceSlots(data.Presets[0].Slots) != 2 {
		t.Errorf("slots = %+v, want two produce slots (one per press-index pair)", data.Presets[0].Slots)
	}
}

// TestComposerPresets_TheCardSuggestsWhereTheCellLastRanTheRecipe is the
// card's pre-fill: the recipe still names PLN_01, but the
// last style built from it has since moved that position to PLN_03. The card
// carries the move, so the pick step suggests PLN_03; the recipe itself is
// unchanged. The read is the claims the builder already holds.
func TestComposerPresets_TheCardSuggestsWhereTheCellLastRanTheRecipe(t *testing.T) {
	t.Parallel()
	fx := scenefixtures.A()
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, fx, "Press A1")
	testdb.SeedRoutingSet(t, db, seeded.ProcessID, "test")
	presets := NewProcessService(db)
	view, err := presets.PresetsFor(seeded.ProcessID)
	testutil.MustNoErr(t, err, "PresetsFor")
	cand := view.Candidates[0]
	if _, err := presets.CreateFromCandidate(seeded.ProcessID, "Press index, two positions", cand.ShapeKey, "s.brown"); err != nil {
		t.Fatalf("CreateFromCandidate: %v", err)
	}
	svc := NewStationService(db)
	before, err := svc.ComposerForProcess(seeded.ProcessID)
	testutil.MustNoErr(t, err, "ComposerForProcess")
	if len(before.Presets) != 1 || before.Presets[0].LastMoves != nil {
		t.Fatalf("cards before any move = %+v, want one with no pre-fill: every member runs the recipe's own spots", before.Presets)
	}
	if _, ok := before.Presets[0].Cells["PLN_01"]; !ok {
		t.Fatalf("the recipe does not name PLN_01: %v", before.Presets[0].Cells)
	}

	// The member style moves PLN_01 to PLN_03 (as SPR's claims were moved, in
	// place), and is the newest write.
	member := cand.Members[0]
	if _, err := db.Exec(`UPDATE style_node_claims SET core_node_name = 'PLN_03', updated_at = datetime('now', '+1 hour')
		WHERE style_id = ? AND core_node_name = 'PLN_01'`, member); err != nil {
		t.Fatalf("move the member's position: %v", err)
	}
	after, err := svc.ComposerForProcess(seeded.ProcessID)
	testutil.MustNoErr(t, err, "ComposerForProcess")
	if got := after.Presets[0].LastMoves; len(got) != 1 || got["PLN_01"] != "PLN_03" {
		t.Errorf("last_moves = %v, want PLN_01 → PLN_03: where the cell last ran the recipe", got)
	}
	if _, ok := after.Presets[0].Cells["PLN_01"]; !ok {
		t.Error("the recipe's own cells changed; the pre-fill is a suggestion beside them")
	}
}

// TestComposerForStation_TheNewPartDoor: the station's composer read draws the
// New part door — new_part, with the carrier types it offers, sorted — only
// where HMI setup is on, Core's last ack names part.create and Core has sent a
// carrier type. Anywhere else both keys are absent and the part list keeps
// its engineer's sentence.
func TestComposerForStation_TheNewPartDoor(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	pid, err := db.CreateProcess("SYN Press", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	station, err := db.CreateOperatorStation(stations.Input{ProcessID: pid, Code: "syn-press", Name: "SYN Press Screen", Enabled: true})
	testutil.MustNoErr(t, err, "station")
	svc := NewStationService(db)
	answers := map[string]bool{protocol.AskPartCreate: true}
	families := map[string]string{"SYN-TOTE-CART": "SYN-FAM", "SYN-CART": "SYN-FAM"}
	svc.SetCoreAnswersResolver(func(kind string) bool { return answers[kind] })
	svc.SetBinTypeFamilies(func() map[string]string { return families })
	read := func(what string) (bool, []string, string) {
		t.Helper()
		out, err := svc.ComposerForStation(station)
		testutil.MustNoErr(t, err, what)
		raw, err := json.Marshal(out)
		testutil.MustNoErr(t, err, what)
		return out.NewPart, out.CarrierTypes, string(raw)
	}
	drawnNot := func(what string) {
		t.Helper()
		on, carriers, raw := read(what)
		if on || carriers != nil || strings.Contains(raw, `"new_part"`) || strings.Contains(raw, `"carrier_types"`) {
			t.Errorf("%s: new_part %v, carrier_types %v; want the door not drawn and both keys absent", what, on, carriers)
		}
	}

	drawnNot("HMI setup off")
	testutil.MustNoErr(t, db.SetFlowComposerEnabled(pid, true), "HMI setup on")
	on, carriers, _ := read("setup on, Core answering, two carriers")
	if !on || !slices.Equal(carriers, []string{"SYN-CART", "SYN-TOTE-CART"}) {
		t.Errorf("new_part %v, carrier_types %v; want the door drawn with SYN-CART, SYN-TOTE-CART", on, carriers)
	}
	answers = map[string]bool{protocol.AskBinLoad: true}
	drawnNot("a Core that answers other kinds only")
	answers = map[string]bool{protocol.AskPartCreate: true}
	families = map[string]string{}
	drawnNot("no carrier type heard from Core")
	svc.SetBinTypeFamilies(nil)
	drawnNot("no carrier resolver")
	svc.SetBinTypeFamilies(func() map[string]string { return map[string]string{"SYN-CART": "SYN-FAM"} })
	svc.SetCoreAnswersResolver(nil)
	drawnNot("no Core-answers resolver")
}
