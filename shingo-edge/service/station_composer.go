package service

import (
	"database/sql"
	"errors"
	"log"
	"sort"
	"strconv"
	"time"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// The Flow Composer's data is built once per request in three shapes, from one
// builder (so an engineer and an operator never see the same part two ways)
// and one read of the claims (ListLiveClaimsByProcess feeds the summaries,
// the cells, the preset counts, the provenance and the Advanced blocks). The
// station view's poll carries only the picker's rows; the composer itself is
// one fetch when it opens, held for the session.

// composerScope says which of the three shapes to build: a widening sequence
// with two forks, under one rule: what a surface already has decides what it
// is sent, and nothing rides one payload twice.
//
//   - Map rides the desktop read only, for its key-route walk; the station's
//     robot panel draws the plant map from its own door (GET
//     /api/operator-stations/{id}/scene, SceneMap).
//   - ComposerStyle.Nodes and .Parts ride the picker scope only, and per-style
//     Claims the desktop scope only: the desktop derives nodes and parts from
//     the cells; the station reads them off the picker block it polls.
//
// PIN: TestComposerRead_DesktopByteBudget, TestComposerStyleFields_TheDerivableOnesRideOnlyThePickerScope
type composerScope int

const (
	// composerPicker is the block the station VIEW carries: the picker's rows
	// and the set-up card's header. No cells, no routing set, no presets, no
	// travel graph.
	composerPicker composerScope = iota
	// composerStation is the station's own composer fetch, made on CHANGEOVER:
	// the recipe cards (with their slots), the part rows and the cell picture.
	// No cells, routing lists, Map or Advanced: the station picks parts and
	// runs recipes, and edits no flow.
	composerStation
	// composerDesktop is the admin read: everything, plus the press as a
	// picture, the Advanced blocks and the plant map.
	composerDesktop
)

func (s composerScope) carriesFlows() bool { return s >= composerStation }

// recentChangeoverWindow bounds the history read that answers "when did this
// style last run" and "what were the last four targets": a style the press
// has not run in its last 200 changeovers shows no "ran" date on its picker
// row, and the read stops growing with the history.
const recentChangeoverWindow = 200

// ComposerForProcess is the desktop's read: everything the station's composer
// fetch carries, plus the whole press as a picture, the Advanced blocks and
// the plant map, from the same builder, so the desktop and the HMI are one
// thing managed in one place. No such process is (nil, nil), which the door
// answers 404.
// PIN: TestProcesses_Composer_NoSuchProcessIs404
func (s *StationService) ComposerForProcess(processID int64) (*domain.ComposerData, error) {
	return s.composerForProcess(processID, true)
}

// ComposerListsForProcess is the desktop Styles tab's poll: the process's
// style and recipe lists exactly as ComposerForProcess builds them, and none
// of what the poll never reads. Above all not the plant map, which is the
// whole scene on every answer while Core has sent one.
func (s *StationService) ComposerListsForProcess(processID int64) (*domain.ComposerData, error) {
	out, err := s.composerForProcess(processID, false)
	if out == nil || err != nil {
		return out, err
	}
	return &domain.ComposerData{Styles: out.Styles, Presets: out.Presets}, nil
}

// composerForProcess builds the desktop's read; whole adds the press picture,
// the routing gaps and the plant map.
func (s *StationService) composerForProcess(processID int64, whole bool) (*domain.ComposerData, error) {
	process, err := s.db.GetProcess(processID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	styles, err := s.db.ListStylesByProcess(processID)
	if err != nil {
		return nil, err
	}
	claims := s.liveClaimsByStyle(processID)
	// One node-list read, handed to the picture and to the preset cards'
	// position order.
	nodes, err := s.db.ListProcessPositionsByProcess(processID)
	if err != nil {
		log.Printf("composer: list process nodes for %d: %v", processID, err)
	}
	out := s.buildComposerData(processID, styles, claims, composerDesktop, func() []processes.Node { return nodes })
	if !whole {
		return out, nil
	}
	// THE ROUTING SET THE BLOCK JUST BUILT, not a second read of it: the
	// picture's staging offers are the enabled staging rows, which is the same
	// list out.Routing carries.
	routing := routingFromBlock(out)
	out.Cell = s.processCellPicture(process, claims, nodes, routing)
	out.RoutingGaps = domain.RoutingGaps(process.Name, routing)
	out.UOPRatios = claimRatios(claims)
	out.Map = s.composerMap()
	return out, nil
}

// claimRatios is each claimed part's UoP ratio above 1, from the claims the
// read already holds (no statement); nil when every part reads at 1.
func claimRatios(claims map[int64][]processes.NodeClaim) map[string]int {
	var out map[string]int
	for _, cs := range claims {
		for _, c := range cs {
			if c.PayloadCode == "" || c.PiecesPerCycle <= 1 {
				continue
			}
			if out == nil {
				out = map[string]int{}
			}
			out[c.PayloadCode] = c.PiecesPerCycle
		}
	}
	return out
}

// ComposerForStation is the station's read, made once when CHANGEOVER opens
// the modal and held for the session: recipes, part rows and its own picture,
// which is the positions plus the process's enabled staging-role routing
// nodes (what the cell could park at, where the board's picture draws what
// the running flow parks at), at no added query. No such station is (nil,
// nil), which the door answers 404; so is a station whose process row is gone
// (the Edge runs SQLite with foreign_keys off, so a deleted process leaves its
// stations).
// PIN: TestOperatorStations_Composer_NoSuchStationIs404
func (s *StationService) ComposerForStation(stationID int64) (*domain.ComposerData, error) {
	station, err := s.db.GetLiveOperatorStation(stationID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	processID := station.ProcessID
	process, err := s.db.GetProcess(processID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	styles, err := s.db.ListStylesByProcess(processID)
	if err != nil {
		return nil, err
	}
	byStyle := s.liveClaimsByStyle(processID)
	// Lazy: the node list is for the preset cards' order and the picture;
	// memoNodes shares one read between them, and none when nothing asks.
	nodes := memoNodes(func() []processes.Node { return s.processNodes(processID) })
	out := s.buildComposerData(processID, styles, byStyle, composerStation, nodes)
	active := map[string]domain.NodeClaim{}
	live := make([]processes.NodeClaim, 0, 32)
	for styleID, rows := range byStyle {
		live = append(live, rows...)
		if process.ActiveStyleID != nil && styleID == *process.ActiveStyleID {
			for _, c := range rows {
				active[c.CoreNodeName] = c
			}
		}
	}
	out.Cell = s.cellPicture(stationID, process, active, live, nodes(), cellPictureOptions{
		stagingOffers: stagingOffers(routingFromBlock(out)),
	})
	// The station edits no flow, so an editor's reads go: the routing lists
	// (the picture already took its staging lanes) and the bare palette, which
	// the part rows replace.
	out.PartRows = s.partRows(out.Palette, styles, byStyle)
	out.Palette, out.Routing, out.RoutingOff = nil, nil, nil
	out.CarrierTypes = s.newPartCarriers(process)
	out.NewPart = len(out.CarrierTypes) > 0
	return out, nil
}

// newPartCarriers is the carrier types the station's New part form offers,
// sorted, or nil where the door is not drawn: HMI setup off (the door is gated
// as the mint is), a Core whose last ack does not name the part.create ask
// (the door would refuse before sending), or no carrier type heard from Core
// (the door takes only one Core sent). In memory: no query.
func (s *StationService) newPartCarriers(process *processes.Process) []string {
	if !process.FlowComposerEnabled || s.coreAnswers == nil || !s.coreAnswers(protocol.AskPartCreate) ||
		s.binTypeFamilies == nil {
		return nil
	}
	families := s.binTypeFamilies()
	if len(families) == 0 {
		return nil
	}
	out := make([]string, 0, len(families))
	for code := range families {
		out = append(out, code)
	}
	sort.Strings(out)
	return out
}

// partRows is the station's part list: each code of the palette with the
// catalog's name and the CATID of a style that runs that part alone. One
// catalog read; a code the catalog does not know keeps its code as the name.
func (s *StationService) partRows(palette []string, styles []processes.Style, byStyle map[int64][]processes.NodeClaim) []domain.ComposerPartRow {
	if len(palette) == 0 {
		return nil
	}
	names := map[string]string{}
	if cat, err := s.db.ListPayloadCatalog(); err == nil {
		for _, e := range cat {
			names[e.Code] = e.Name
		}
	} else {
		log.Printf("composer: payload catalog for part rows: %v", err)
	}
	catid := map[string]string{}
	for _, st := range styles {
		if st.ExpectedCATID == "" {
			continue
		}
		parts := map[string]bool{}
		for _, c := range byStyle[st.ID] {
			if c.PayloadCode != "" {
				parts[c.PayloadCode] = true
			}
		}
		if len(parts) != 1 {
			continue
		}
		for code := range parts {
			if catid[code] == "" {
				catid[code] = st.ExpectedCATID
			}
		}
	}
	out := make([]domain.ComposerPartRow, 0, len(palette))
	for _, code := range palette {
		out = append(out, domain.ComposerPartRow{Code: code, Name: names[code], CATID: catid[code]})
	}
	return out
}

// memoNodes makes a node-list reader that reads at most once, however many
// callers want it. The preset order and the picture both do on this read; only
// the preset order does when the cell has presets and no picture is asked for.
func memoNodes(read func() []processes.Node) func() []processes.Node {
	var (
		once  bool
		cache []processes.Node
	)
	return func() []processes.Node {
		if !once {
			once, cache = true, read()
		}
		return cache
	}
}

// processNodes is the node list, fail-open with a line.
func (s *StationService) processNodes(processID int64) []processes.Node {
	nodes, err := s.db.ListProcessPositionsByProcess(processID)
	if err != nil {
		log.Printf("composer: list process nodes for %d: %v", processID, err)
	}
	return nodes
}

// liveClaimsByStyle is THE claims read for a composer build: one query for
// the whole process, grouped by style in the order ListClaims would have
// given each one.
func (s *StationService) liveClaimsByStyle(processID int64) map[int64][]processes.NodeClaim {
	rows, err := processes.ListLiveClaimsByProcess(s.db.DB, processID)
	if err != nil {
		log.Printf("composer: list live claims for process %d: %v", processID, err)
		return map[int64][]processes.NodeClaim{}
	}
	out := make(map[int64][]processes.NodeClaim, 16)
	for _, c := range rows {
		out[c.StyleID] = append(out[c.StyleID], c)
	}
	return out
}

// buildComposerData assembles one of the three shapes from rows already read.
// It issues no per-style query.
func (s *StationService) buildComposerData(processID int64, styles []processes.Style,
	claims map[int64][]processes.NodeClaim, scope composerScope,
	nodes func() []processes.Node) *domain.ComposerData {
	out := &domain.ComposerData{}

	lastRun, recent := s.changeoverHistory(processID)
	out.RecentTargets = recent

	for _, st := range styles {
		rows := claims[st.ID]
		cs := domain.ComposerStyle{
			ID: st.ID, Name: st.Name, CATID: st.ExpectedCATID,
			LastRun:    lastRun[st.ID],
			ClaimCount: len(rows),
		}
		seenMode := map[string]bool{}
		seenPart := map[string]bool{}
		for _, c := range rows {
			m := string(c.SwapMode)
			if m != "" && !seenMode[m] {
				seenMode[m] = true
				cs.Modes = append(cs.Modes, m)
			}
			// Nodes and parts are the picker's only (composerScope); Modes
			// rides every scope, a word or two per style that the picker
			// row and the set-up card read.
			if scope != composerPicker {
				continue
			}
			cs.Nodes = append(cs.Nodes, c.CoreNodeName)
			if c.PayloadCode != "" && !seenPart[c.PayloadCode] {
				seenPart[c.PayloadCode] = true
				cs.Parts = append(cs.Parts, domain.ComposerPart{
					PayloadCode: c.PayloadCode, Node: c.CoreNodeName,
				})
			}
		}
		if scope == composerPicker {
			cells := make([]domain.FlowCell, 0, len(rows))
			for _, c := range rows {
				cells = append(cells, domain.Collapse(c))
			}
			cs.Spots = len(domain.PayloadSlots(cells))
		}
		if scope == composerDesktop {
			// The cells, the provenance and the Advanced blocks are the
			// composer's: a polling board does not collapse claims into cells
			// it will not draw.
			for _, c := range rows {
				cs.Claims = append(cs.Claims, domain.Collapse(c))
			}
			cs.SavedFrom, cs.SavedOn = flowProvenance(rows)
		}
		if scope == composerDesktop && len(rows) > 0 {
			adv := make(map[string]domain.FlowAdvanced, len(rows))
			for i := range rows {
				adv[rows[i].CoreNodeName] = *domain.AdvancedOf(&rows[i])
			}
			cs.Advanced = adv
		}
		out.Styles = append(out.Styles, cs)
	}

	if !scope.carriesFlows() {
		return out
	}

	// The part set, below the picker's return: one union read when the
	// composer opens, never on the poll.
	out.Palette = s.processPalette(processID)

	routing := s.routingNodes(processID)
	for _, r := range routing {
		if !r.Enabled {
			// A retired lane is not offered, but is counted, so a role whose
			// every row is off can say so rather than draw an empty heading.
			if out.RoutingOff == nil {
				out.RoutingOff = map[string][]string{}
			}
			out.RoutingOff[r.Role] = append(out.RoutingOff[r.Role], r.CoreNodeName)
			continue
		}
		// Sequence travels (composer-model.js defaultRouting picks a cell's
		// default by the lowest); Label does not, since its one writer
		// (desktop-bodies.js routingAdd) sets it to the node name.
		out.Routing = append(out.Routing, domain.ComposerRoutingNode{
			CoreNodeName: r.CoreNodeName, Role: r.Role, Sequence: r.Sequence,
		})
	}

	out.Presets = s.composerPresets(processID, claims, nodes, routing, scope)
	return out
}

// changeoverHistory answers both history questions from one bounded read: the
// day each style last ran, and the last four distinct targets. The rows
// arrive newest-first (idx_changeovers_process_started), so the first time a
// style is seen is its latest changeover for both answers, with no re-sort.
func (s *StationService) changeoverHistory(processID int64) (map[int64]string, []int64) {
	lastRun := map[int64]string{}
	var recent []int64
	cos, err := s.db.ListRecentProcessChangeovers(processID, recentChangeoverWindow)
	if err != nil {
		return lastRun, nil
	}
	seenTarget := map[int64]bool{}
	for _, co := range cos {
		if co.ToStyleID == 0 {
			continue
		}
		// The last four distinct targets, or a press that ran two parts all
		// week fills the group with one name.
		if !seenTarget[co.ToStyleID] {
			seenTarget[co.ToStyleID] = true
			if len(recent) < 4 {
				recent = append(recent, co.ToStyleID)
			}
		}
		when := co.StartedAt
		if co.CompletedAt != nil {
			when = *co.CompletedAt
		}
		if when.IsZero() {
			continue
		}
		// Formatted here rather than in the JS so "ran 08-29" is one
		// implementation and not a date library on a touch screen.
		if _, seen := lastRun[co.ToStyleID]; !seen {
			lastRun[co.ToStyleID] = when.Format("01-02")
		}
	}
	return lastRun, recent
}

// composerMap is the geometry cache in the shared scene shape for the desktop
// composer read: SceneMap's builder and keys. Its one reader is the desktop's
// key-route walk (composer-model.js viaWaypoints, over shared/scene-net.js);
// nothing draws it. Nil when the cache is empty or holds no point or no edge,
// and the key-route picker then says there is no plant map rather than guess
// a network from the node list.
func (s *StationService) composerMap() *domain.ComposerMap {
	g := s.SceneGeometry()
	if g == nil || len(g.Edges) == 0 || len(g.Points) == 0 {
		return nil
	}
	return sceneMap(g)
}

// SceneGeometry is the geometry cache, as the resolver hands it: nil before
// the first complete response and while Core holds no scene.
func (s *StationService) SceneGeometry() *domain.SceneGeometry {
	if s.sceneGeometry == nil {
		return nil
	}
	return s.sceneGeometry()
}

// SceneMap is g in the shared scene shape for the operator
// station's robot panel (GET /api/operator-stations/{id}/scene): composerMap's
// builder, so every edge endpoint is placed. Nil when g holds no point.
func SceneMap(g *domain.SceneGeometry) *domain.ComposerMap {
	if g == nil || len(g.Points) == 0 {
		return nil
	}
	return sceneMap(g)
}

// sceneMap builds the map from g: every point, and every edge as its two
// names and, on a curved one, its handles.
func sceneMap(g *domain.SceneGeometry) *domain.ComposerMap {
	m := &domain.ComposerMap{
		// The cache's revision: which pull this is. The robot panel's door
		// answers it in this body and as its ETag (apiStationScene).
		Revision: g.Revision,
		Points:   make(map[string]domain.ComposerMapPoint, len(g.Points)),
		Edges:    make([]domain.ComposerMapEdge, 0, len(g.Edges)),
	}
	for name, p := range g.Points {
		m.Points[name] = domain.ComposerMapPoint{Class: p.ClassName, X: p.X, Y: p.Y}
	}
	// Every endpoint is a point: Core sends points and edges apart, so an
	// edge may name a point the list lacks, and it is placed from the edge's
	// own coordinates. Points[e.From] then always resolves.
	place := func(name string, x, y float64) {
		if _, ok := m.Points[name]; !ok {
			m.Points[name] = domain.ComposerMapPoint{X: x, Y: y}
		}
	}
	for _, e := range g.Edges {
		place(e.From, e.FromX, e.FromY)
		place(e.To, e.ToX, e.ToY)
		m.Edges = append(m.Edges, domain.ComposerMapEdge{From: e.From, To: e.To, Handles: e.Handles})
	}
	return m
}

// processCellPicture draws the cell for the whole process — stationID 0, the
// scope cellPositionNames documents. Every input is one the caller already
// has: the claims it read for the style blocks, and the node list it read for
// the preset order.
func (s *StationService) processCellPicture(process *processes.Process,
	byStyle map[int64][]processes.NodeClaim, nodes []processes.Node,
	routing []domain.RoutingNode) *domain.CellPicture {

	active := map[string]domain.NodeClaim{}
	live := make([]processes.NodeClaim, 0, 32)
	for styleID, rows := range byStyle {
		live = append(live, rows...)
		if process.ActiveStyleID != nil && styleID == *process.ActiveStyleID {
			for _, c := range rows {
				active[c.CoreNodeName] = c
			}
		}
	}
	// stationID 0 — every station of this process, the desktop's scope.
	return s.cellPicture(0, process, active, live, nodes, cellPictureOptions{
		stagingOffers: stagingOffers(routing),
	})
}

// stagingOffers is the enabled staging-role members of a process's routing
// set: what this cell may park at, drawn on the composer's picture whether or
// not the running flow uses them. Enabled only, like every offer the composer
// makes.
func stagingOffers(routing []domain.RoutingNode) []string {
	var out []string
	for _, r := range routing {
		if r.Enabled && r.Role == domain.RoutingRoleStaging {
			out = append(out, r.CoreNodeName)
		}
	}
	return out
}

// flowProvenance is where a style's flow came from and when, for the set-up
// card's dim line, read off the claims (the flow): the newest updated_at and
// the surface every claim agrees on. Claims that disagree (half written from
// the desktop, half from the station) name no surface, so the card says when
// and not where rather than invent one. The date is formatted here, like
// LastRun, rather than by a date library on a touch screen.
func flowProvenance(claims []processes.NodeClaim) (from, on string) {
	var newest time.Time
	src := ""
	for i, c := range claims {
		// UpdatedAt is a pointer: a row the store has never rewritten has none.
		if c.UpdatedAt != nil && c.UpdatedAt.After(newest) {
			newest = *c.UpdatedAt
		}
		switch {
		case i == 0:
			src = c.Source
		case c.Source != src:
			src = "" // they disagree; say nothing
		}
	}
	switch src {
	case domain.ClaimSourceAdmin:
		from = "the desktop"
	case domain.ClaimSourceHMI:
		// The station that saved it, by the name on the floor.
		for _, c := range claims {
			if c.CalledBy != "" {
				from = c.CalledBy
				break
			}
		}
	}
	if !newest.IsZero() {
		on = newest.Format("01-02")
	}
	return from, on
}

// routingNodes is the process's routing set, failing open with a log line: a
// set that could not be read and an empty one both reach the screens as "no
// options", and only the log tells them apart.
func (s *StationService) routingNodes(processID int64) []domain.RoutingNode {
	rows, err := s.db.ListRoutingNodes(processID)
	if err != nil {
		log.Printf("composer: list routing nodes for %d: %v", processID, err)
		return nil
	}
	return rows
}

// processPalette is the part set every part picker offers. Fail-open with a
// line, like its siblings: a composer that opens with no parts to choose from
// is bad, and one that does not open at all is worse.
func (s *StationService) processPalette(processID int64) []string {
	codes, err := s.db.ProcessPalette(processID)
	if err != nil {
		log.Printf("composer: part set for process %d: %v", processID, err)
		return nil
	}
	return codes
}

// cellOrder is the process's position names in the order the cell has them,
// which is the order every surface prints a shape's positions in. See
// domain.PresetShapeNodes.
//
// Named for the cell, not a press: a 4x2 is a weld cell, and the order of its
// positions is not a fact about presses.
func cellOrder(nodes []processes.Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.CoreNodeName)
	}
	return out
}

// composerPresets turns stored presets into strip cards, parsed through
// domain.ParseRecipe (the {"cells": ...} object CreateFlowPreset stores). The
// card's glyph needs one mode; cells that disagree draw the empty glyph. The
// node list arrives as a function, called after the no-presets return, so a
// cell with none pays no node-list query. Each card carries its spots (where
// each of the recipe's places may go, pre-fill included), its stale sentences
// (domain.ReadRecipe: a role with no node, a node the process lost) and its
// groups (without Advanced on the station's scope), all from rows in hand.
// PIN: TestComposerPresets_AStoredPresetRendersACard, TestComposerBlock_PresetMemberCountsShortCircuit
func (s *StationService) composerPresets(processID int64, claims map[int64][]processes.NodeClaim,
	nodes func() []processes.Node, routing []domain.RoutingNode, scope composerScope) []domain.ComposerPreset {

	rows, err := s.db.ListFlowPresets(processID, false)
	if err != nil || len(rows) == 0 {
		// No presets: no member count and no node list.
		return nil
	}
	positions := nodes()
	pressOrder := cellOrder(positions)
	at := map[string]int{}
	for i, n := range pressOrder {
		at[n] = i
	}
	members := presetMemberCounts(claims)
	// The card is the newest non-archived version of each name; every
	// version is the recipe for the count (a style built from v1 used it).
	enabled, versions := domain.EnabledRecipes(rows)
	parsed := make([][]domain.FlowCell, len(enabled))
	grouped := make([][]domain.RecipeGroup, len(enabled))
	findings := make([][]string, len(enabled))
	rules := domain.SpotRules{Positions: positions, Lanes: domain.StagingLanes(routing)}
	for i, p := range enabled {
		cells, groups, err := domain.ParseRecipe(p.FlowJSON)
		if err != nil {
			// A preset that does not parse is not a card to offer. It also
			// cannot have come from this edge's own writer, so it is worth a
			// line rather than a silent skip.
			log.Printf("composer: preset %d (%s v%d) does not parse, no card offered: %v", p.ID, p.Name, p.Version, err)
			continue
		}
		// As the process's Settings have it now, from the rows above: resolving
		// costs this read no statement.
		read := domain.ReadRecipe(p.Name, cells, groups, positions, routing)
		parsed[i], grouped[i], findings[i] = read.Cells, read.Groups, read.Findings
		rules.Enabled = append(rules.Enabled, read.Cells)
	}
	var out []domain.ComposerPreset
	for i, p := range enabled {
		cells, groups := parsed[i], grouped[i]
		if cells == nil {
			continue
		}
		card := domain.ComposerPreset{
			// The ID is the preset's id, not its name: a tap has to resolve
			// to one version, and two versions of a name share the name.
			ID: strconv.FormatInt(p.ID, 10), Name: p.Name,
			Cells: map[string]domain.FlowCell{}, Groups: cardGroups(groups, scope),
		}
		for _, c := range cells {
			card.Cells[c.CoreNodeName] = c
		}
		card.Mode = oneMode(cells)
		card.Where = domain.PresetShapeNodeWord(cells, pressOrder)
		card.Use = presetUse(members[p.ID])
		// The Spots step's rule and its pre-fill, off the claims already
		// read: no statement. The pre-fill keeps only what the rule allows.
		used := domain.RecipeUsedClaims(versions[p.Name], claims)
		card.Spots = domain.RecipeSpots(cells, groups, used, rules)
		card.LastMoves = domain.LegalSpotMoves(cells, groups, used, rules,
			domain.RecipeLastUsedMoves(cells, versions[p.Name], claims))
		card.Stale = findings[i]
		card.Slots = domain.PayloadSlots(cells)
		sort.SliceStable(card.Slots, func(i, j int) bool { return slotAt(at, card.Slots[i]) < slotAt(at, card.Slots[j]) })
		out = append(out, card)
	}
	return out
}

// cardGroups is a recipe's groups as its card carries them: whole on the
// desktop's scope, and on the station's with only the one Advanced field the
// station reads — which robot fetches the empty, which the card's line says
// (composer-model CARDLINE). A copy either way; the parsed groups are the
// caller's.
func cardGroups(groups []domain.RecipeGroup, scope composerScope) []domain.RecipeGroup {
	if len(groups) == 0 {
		return nil
	}
	out := append([]domain.RecipeGroup(nil), groups...)
	if scope != composerDesktop {
		for i := range out {
			out[i].Advanced = stationAdvanced(out[i].Advanced)
		}
	}
	return out
}

// stationAdvanced is a group's Advanced as the station reads it: the robot
// that fetches the empty when the group says Robot 2, and nothing otherwise.
func stationAdvanced(a *domain.RecipeAdvanced) *domain.RecipeAdvanced {
	if a == nil || a.RefillBy.OrDefault() == protocol.RefillByClearingRobot {
		return nil
	}
	return &domain.RecipeAdvanced{RefillBy: a.RefillBy}
}

// presetMemberCounts is how many of the process's parts run each preset: the
// claims that point at it, counted by style, from the claims already read.
// Parts, not positions (the card states its positions on its own line): "used
// by 8 parts" is the floor's evidence that a shape is the right one. It reads
// provenance off the claim rows, as the desktop's Used by column does, not the
// shape compare: a drifted member still came from the preset, and the floor
// is not shown drift.
func presetMemberCounts(claims map[int64][]processes.NodeClaim) map[int64]int {
	out := map[int64]int{}
	for _, rows := range claims {
		for _, c := range rows {
			if c.SourcePresetID != nil {
				out[*c.SourcePresetID]++
				break // one part, counted once, however many positions it has
			}
		}
	}
	return out
}

// presetUse is the strip card's third line: how many parts run this shape. It
// carries no bin word: the bin is a fact about a style, the card is
// per-process, and the press's parts do not all travel in one thing. A shape
// nobody runs says "not used yet", since a zero reads as a broken count.
func presetUse(members int) string {
	switch members {
	case 0:
		return "not used yet"
	case 1:
		return "used by 1 part"
	}
	return "used by " + strconv.Itoa(members) + " parts"
}

// routingFromBlock reads the routing set back off the block that was just
// built, so the picture's staging offers and the position panel's staging
// options are one list read once.
//
// COMPOSER ROWS, NOT STORE ROWS: what reaches this point has already been
// filtered to the enabled members (buildComposerData drops the rest into
// RoutingOff), so `Enabled` is true by construction and is set here to say so
// rather than left false for stagingOffers to mis-read.
func routingFromBlock(out *domain.ComposerData) []domain.RoutingNode {
	rows := make([]domain.RoutingNode, 0, len(out.Routing))
	for _, r := range out.Routing {
		rows = append(rows, domain.RoutingNode{
			CoreNodeName: r.CoreNodeName, Role: r.Role, Sequence: r.Sequence, Enabled: true,
		})
	}
	return rows
}

// slotAt is a slot's place in picture order: its first position's index, and
// after every known position when the press no longer has it.
func slotAt(at map[string]int, s domain.Slot) int {
	if i, ok := at[s.Nodes[0]]; ok {
		return i
	}
	return len(at)
}
