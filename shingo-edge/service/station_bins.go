package service

import (
	"log"
	"slices"
	"sort"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// station_bins.go — the bins a station's board draws, and what the board is
// told about them.
//
// ONE LIST PER STATION, BUILT WHEN THE PLANT CHANGES, NEVER PER BUILD. A board
// reads the bins at its tiles' nodes, at its dedicated loaders' buffer spots
// (the buffer strip and a home's CLEAR BIN) and at its unloaders' (consume,
// or a stage 2) outbound-group members (the empties). The names come from
// process_nodes, the loaders Core sent and the group membership the node list
// carried, so the list is held and rebuilt only when one of the three has
// moved: one statement on the first build after a change, none on the next.
// The station view reads
// every name's row from the Edge's copy of the bins feed (www
// stampStationBins), with no call to Core, pinned by
// TestStationView_NoCoreReadPerBuild (www).

// binNodes is every station's bin list as of one plant state.
type binNodes struct {
	key    binNodesKey
	loaded bool
	// byStation is each station's list, sorted, each name once.
	byStation map[int64][]string
	// all is every station's list together, sorted, each name once.
	all []string
	// outbound is the members of each listed unloader's outbound group,
	// by group name, in the group's order.
	outbound map[string][]string
	// nodes is every process node by (process, core node), from the same
	// read: the board finds a fed press's outside position here (SEND BACK),
	// with no read of its own.
	nodes map[curtainKey]processes.Node
}

// binNodesKey is the plant state a list was built from: the process_nodes
// generation, the node list's (which replaces the group membership) and the
// loaders'.
type binNodesKey struct{ nodes, plant, loaders uint64 }

// SetLoaderGenerationResolver injects the counter that moves whenever the
// Edge's copy of Core's loaders is replaced, so the board's bin lists know to
// rebuild. Optional; unset reads as 0 (an Edge with no engine, whose loaders do
// not change either).
func (s *StationService) SetLoaderGenerationResolver(r func() uint64) { s.loaderGeneration = r }

func (s *StationService) binNodesKeyNow() binNodesKey {
	k := binNodesKey{nodes: processes.NodeGeneration(), plant: s.plantGen()}
	if s.loaderGeneration != nil {
		k.loaders = s.loaderGeneration()
	}
	return k
}

// BinNodes is the Core node names a station's board reads bins at: its tiles'
// nodes (and the stationless positions of its processes a changeover adopts
// onto it), its dedicated loaders' buffer spots and its unloaders' (consume,
// or a stage 2) outbound-group members. Sorted, each once; nil when the
// station has none or the list could not be read.
func (s *StationService) BinNodes(stationID int64) []string {
	return s.heldBinNodes().byStation[stationID]
}

// WatchedBinNodes is BinNodes over every station: the Core node names this
// Edge's operator stations draw, sorted, each once. It is the bins watch list
// this Edge publishes to Core; built from the same held lists, so it costs no
// statement between plant changes and never a call to Core.
func (s *StationService) WatchedBinNodes() []string {
	return s.heldBinNodes().all
}

// SetBinNodesChangedFunc injects what runs when a rebuild of the lists finds
// the watched names (WatchedBinNodes) different from the last build's: the
// engine publishes its watch list at once. Called after the lists are held,
// with no lock held. Optional.
func (s *StationService) SetBinNodesChangedFunc(fn func()) { s.binNodesChanged = fn }

// heldBinNodes is the lists, rebuilt when the plant has moved since they were
// built. A failed read is not held: this build gets no lists and the next
// tries again.
func (s *StationService) heldBinNodes() binNodes {
	s.binsMu.Lock()
	key := s.binNodesKeyNow()
	if s.bins.loaded && s.bins.key == key {
		held := s.bins
		s.binsMu.Unlock()
		return held
	}
	rows, err := s.db.ListProcessNodes()
	if err != nil {
		s.binsMu.Unlock()
		log.Printf("station view: read process nodes for the bin lists: %v", err)
		return binNodes{}
	}
	places, err := s.db.ListClaimWatchPlaces()
	if err != nil {
		s.binsMu.Unlock()
		log.Printf("station view: read the claims' places for the bin lists: %v", err)
		return binNodes{}
	}
	built := s.buildBinNodes(rows)
	built.all = withClaimPlaces(built.all, rows, places)
	// THE LOADER WINDOWS: every cached loader position's node joins the watch
	// list, so a loader's windows are tracked from the moment the loader
	// syncs - not only after a claim references them. Without this, a newly
	// created loader's windows get no bins-feed rows and the board's tiles
	// show nothing.
	windows, err := s.db.LoaderWindowNames()
	if err != nil {
		log.Printf("station view: read loader window names for the bin lists: %v", err)
	} else {
		wset := make(map[string]bool, len(built.all)+len(windows))
		for _, n := range built.all {
			wset[n] = true
		}
		for _, w := range windows {
			wset[w] = true
		}
		built.all = sortedNames(wset)
	}
	built.nodes = make(map[curtainKey]processes.Node, len(rows))
	for _, n := range rows {
		if n.CoreNodeName != "" {
			built.nodes[curtainKey{n.ProcessID, n.CoreNodeName}] = n
		}
	}
	built.key, built.loaded = key, true
	changed := !slices.Equal(built.all, s.bins.all) || !s.bins.loaded
	s.bins = built
	s.binsMu.Unlock()
	if changed && s.binNodesChanged != nil {
		s.binNodesChanged()
	}
	return built
}

// buildBinNodes builds every station's list from the live process nodes.
//
// A STATIONLESS NODE IS LISTED ON EVERY STATION OF ITS PROCESS: a press-index
// extension position has no station of its own, and a changeover adopts it
// onto the board running it (adoptChangeoverParticipants). Listing it ahead of
// the changeover keeps the list a function of the plant, not of the moment.
// currentBinNodes is the held lists when they are loaded and current, with no
// read: the view build asks it (sendBackOutsides) so a poll pays nothing for a
// fed press's outside. Every poll refreshes the lists after the build
// (StampBins), as the bins watch does, so they are current but for the first
// poll after process_nodes moves.
func (s *StationService) currentBinNodes() (binNodes, bool) {
	s.binsMu.Lock()
	defer s.binsMu.Unlock()
	if s.bins.loaded && s.bins.key == s.binNodesKeyNow() {
		return s.bins, true
	}
	return binNodes{}, false
}

func (s *StationService) buildBinNodes(rows []processes.Node) binNodes {
	groups := s.GroupMembers()
	stationsOf := map[int64][]int64{}
	for _, n := range rows {
		if n.OperatorStationID != nil && !slices.Contains(stationsOf[n.ProcessID], *n.OperatorStationID) {
			stationsOf[n.ProcessID] = append(stationsOf[n.ProcessID], *n.OperatorStationID)
		}
	}
	out := binNodes{byStation: map[int64][]string{}, outbound: map[string][]string{}}
	sets := map[int64]map[string]bool{}
	for _, n := range rows {
		if n.CoreNodeName == "" {
			continue
		}
		names := append([]string{n.CoreNodeName}, s.loaderBinNodes(n.CoreNodeName, groups, out.outbound)...)
		targets := stationsOf[n.ProcessID]
		if n.OperatorStationID != nil {
			targets = []int64{*n.OperatorStationID}
		}
		for _, sid := range targets {
			if sets[sid] == nil {
				sets[sid] = map[string]bool{}
			}
			for _, name := range names {
				sets[sid][name] = true
			}
		}
	}
	all := map[string]bool{}
	for sid, set := range sets {
		out.byStation[sid] = sortedNames(set)
	}
	for _, set := range sets {
		for name := range set {
			all[name] = true
		}
	}
	out.all = sortedNames(all)
	return out
}

// loaderBinNodes is the names a loader tile at coreNode adds to its board's
// list: a dedicated loader's buffer spots; an unloader's (consume, or a stage
// 2 whatever its role) outbound-group members, recorded in outbound. A
// stage-1 unloader adds none: its group is stage 2's windows, which no board
// reads as empties.
func (s *StationService) loaderBinNodes(coreNode string, groups, outbound map[string][]string) []string {
	if s.loaders == nil {
		return nil
	}
	l, err := s.loaders.LoaderForNode(domain.NodeID(coreNode))
	if err != nil || l == nil {
		return nil
	}
	var names []string
	if l.IsDedicated() {
		for _, pos := range l.Positions() {
			if pos.IsBuffer() {
				names = append(names, string(pos.Node))
			}
		}
	}
	if l.ActsAsUnloader() && !l.LeavesBare() {
		if members := groups[l.OutboundDest()]; len(members) > 0 {
			outbound[l.OutboundDest()] = members
			names = append(names, members...)
		}
	}
	return names
}

func sortedNames(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// BoardBin is one node's bin as the board reads it: its row in the Edge's copy
// of Core's node-bins feed. The board asks whether a bin holds parts
// (Stocked), never how many: the row's count (DisplayUOP) is as of its last
// push, and the board only shows it.
type BoardBin struct {
	protocol.NodeBinsRow
}

// BoardBinsFromCopy is the Edge's copy of the node-bins feed as board bins.
func BoardBinsFromCopy(rows map[string]protocol.NodeBinsRow) map[string]BoardBin {
	out := make(map[string]BoardBin, len(rows))
	for name, r := range rows {
		out[name] = BoardBin{NodeBinsRow: r}
	}
	return out
}

// StampBins puts what one read of the board's list found onto the view:
//
//   - each tile's bin_state, from its node's row;
//   - once per dedicated loader with buffer spots, the strip (loader.buffer)
//     in the plant's order, on the loader of its first home in that order
//     that is a tile of this board (stripTile);
//   - on a home holding a stocked bin of its part, the spot whose partial its
//     clear would bring home (buffer_partial), unless the loader's Clear
//     partials is off;
//   - the board's empties, from its unloader's outbound group;
//   - each cart's tote numbers and its count for display, from its row;
//   - from the group lines of the Edge's copy (groups; nil from
//     a Core that sends none): each window's assignment, and the empties'
//     wants, per type and per wanted height.
//
// read is false when the bins are not known (the read failed, or no copy is
// held): no tile gets a bin, the strip's spots are unknown, and nothing else
// is stamped.
func (s *StationService) StampBins(view *domain.OperatorStationView, rows map[string]BoardBin, read bool, groups []protocol.NodeBinsGroup) {
	held := s.heldBinNodes()
	// THE STAGE-2 BANNER: the loader's group's wants, from the feed's group
	// lines - what the pulling lines' levels ask for, the bin types the
	// operator loads before choosing. Stage 2 only; the group's name is the
	// stage-2 loader's own, carried on its tiles.
	var stage2Name string
	for i := range view.Nodes {
		if tl := view.Nodes[i].Loader; tl != nil && tl.TakesBare && tl.Name != "" {
			stage2Name = tl.Name
			break
		}
	}
	if stage2Name != "" {
		for _, g := range groups {
			if g.Group == stage2Name {
				view.Stage2Wants = g.Wants
				break
			}
		}
	}
	stripped := map[domain.LoaderID]bool{}
	for i := range view.Nodes {
		tile := &view.Nodes[i]
		name := tile.Node.CoreNodeName
		stampSendBack(tile, rows)
		if row, ok := rows[name]; ok && name != "" {
			tile.BinState = nodeBinState(row)
			stocked := row.Stocked
			tile.BinStocked = &stocked
			if row.TotesOnCart != nil || protocol.IsToteType(row.TotesPerLayer) {
				tile.BinTotes = &domain.BinTotes{TotesOnCart: row.TotesOnCart, TotesPerLayer: row.TotesPerLayer}
			}
			tile.BinDisplayUOP = row.DisplayUOP
		}
		if a := AssignmentAt(groups, name); a != nil && read {
			tile.Assignment = a
		}
		if tile.Loader == nil || s.loaders == nil {
			continue
		}
		l, err := s.loaders.LoaderForNode(domain.NodeID(name))
		if err != nil || l == nil || !l.IsDedicated() {
			continue
		}
		if _, done := stripped[l.ID()]; !done && name == stripTile(l, view.Nodes) {
			stripped[l.ID()] = true
			tile.Loader.Buffer = bufferStrip(l, view.Nodes, rows, read)
		}
		tile.BufferPartial = bufferPartialFor(l, name, rows)
	}
	if read {
		view.Empties = s.boardEmpties(view, held.outbound, rows, groups)
	}
}

// nodeBinState is a board bin as a tile's bin; the count is 0 but for a held
// partial's declared count, the one the row carries (the tile's BinStocked
// says whether it holds parts). A bare cart's type is the
// marker Core stamps between the stages of a two-stage unloader, bookkeeping
// and never an operator's word, so only the bare flag reaches the tile (the
// rule enrichViewBinState applies on the Production page;
// TestEnrichViewBinState_BareCartCarriesNoMarkerCode).
func nodeBinState(row BoardBin) *domain.NodeBinState {
	binTypeCode := row.BinTypeCode
	if row.Bare {
		binTypeCode = ""
	}
	var uop int
	if row.HeldSince != "" {
		uop = row.HeldUOP // a held partial's count, which the copy carries
	}
	return &domain.NodeBinState{
		BinID:             row.BinID,
		BinLabel:          row.BinLabel,
		BinTypeCode:       binTypeCode,
		Bare:              row.Bare,
		PayloadCode:       row.PayloadCode,
		UOPRemaining:      uop,
		Manifest:          row.Manifest,
		ManifestConfirmed: row.ManifestConfirmed,
		Occupied:          row.Occupied,
		UOPCapacity:       row.UOPCapacity,
		HeldSince:         row.HeldSince,
		HeldFor:           row.HeldFor,
		Partial:           row.Partial,
		HoldPushAt:        row.HoldPushAt,
	}
}

// stripTile is the tile that carries a dedicated loader's buffer strip: its
// first home, in the plant's order, that is a tile of this board. ONCE PER
// LOADER, NOT PER TILE: the strip is the loader's, and on every tile it was
// the same list repeated (about 7 KB raw on a 22-home board). The key keeps
// the wire's name, tile.loader.buffer; the glass reads it from the tile that
// has it. "" when no home of the loader is on the board. Pinned by
// TestStampBins_OneTileOfALoaderCarriesItsStrip.
func stripTile(l *domain.Loader, tiles []domain.StationNodeView) string {
	onBoard := make(map[string]bool, len(tiles))
	for _, t := range tiles {
		onBoard[t.Node.CoreNodeName] = true
	}
	for _, pos := range l.Positions() {
		if !pos.IsBuffer() && onBoard[string(pos.Node)] {
			return string(pos.Node)
		}
	}
	return ""
}

// bufferStrip is a dedicated loader's buffer spots in the plant's order (the
// order Positions keeps), each with what stands there; nil for a loader with
// no buffer spot.
//
// A SPOT WHOSE CLEAR IS IN FLIGHT COUNTS AS AN EMPTY. A live move with no
// part from a board home to the spot, on the home's orders, is carrying the
// home's emptied carrier there, so the spot is about to hold an empty: the
// buffer is not "full with no empties" while it runs. Core's home clear files
// such a move on its spot arm (the empty's move, pushed to the station as a
// plain row; Core's dispatch/clear_home.go).
func bufferStrip(l *domain.Loader, tiles []domain.StationNodeView, rows map[string]BoardBin, read bool) []domain.BufferSpot {
	clearing := map[string]bool{}
	for _, tile := range tiles {
		if !l.Contains(domain.NodeID(tile.Node.CoreNodeName)) {
			continue
		}
		for _, o := range tile.Orders {
			if o.PayloadCode == "" && o.SourceNode == tile.Node.CoreNodeName && !protocol.IsTerminal(o.Status) {
				clearing[o.DeliveryNode] = true
			}
		}
	}
	var strip []domain.BufferSpot
	for _, pos := range l.Positions() {
		if !pos.IsBuffer() {
			continue
		}
		node := string(pos.Node)
		state := domain.SpotUnknown
		if row, ok := rows[node]; read && ok {
			state = spotState(row)
		}
		if clearing[node] {
			state = domain.SpotEmpty
		}
		strip = append(strip, domain.BufferSpot{Node: node, State: state})
	}
	return strip
}

// spotState is what a read buffer spot holds (a ruling on the brief's C3:
// "Unknown spots (occupied with a count of 0 or below, occupied with no
// payload, or not read) are neither open nor empty"):
//
//   - open: nothing stands there;
//   - empty: occupied, no part, not stocked. Taken literally, "occupied with
//     no payload" is unknown, but that is exactly what a clear leaves (Core
//     empties a carrier to a blank part and a count of 0, emptiedCarrierSET),
//     so read literally no spot could ever be empty; this reading was ruled;
//   - partial: a part, stocked, below its capacity (Core's Partial);
//   - full: a part, stocked, at or over its capacity, or with none: anything
//     over the part's UOP is a full;
//   - unknown: a part that is not stocked, a stocked bin with no part, or a
//     spot not read (bufferStrip).
//
// The wire carries these five states only. A spot a home's clear is in flight
// to is stamped empty (bufferStrip); the glass draws it as coming from the
// home's orders, where that move stands. Pinned by
// TestStampBins_BufferStrip.
func spotState(row BoardBin) string {
	switch {
	case !row.Occupied:
		return domain.SpotOpen
	case row.PayloadCode == "" && !row.Stocked:
		return domain.SpotEmpty
	case row.PayloadCode != "" && row.Partial:
		return domain.SpotPartial
	case row.PayloadCode != "" && row.Stocked:
		return domain.SpotFull
	default:
		return domain.SpotUnknown
	}
}

// bufferPartialFor is the spot whose partial a clear of the home at node would
// bring home: the home holds a stocked bin of its own part, full or partial,
// and the first buffer spot in the plant's order holds a partial of the same
// part (Core's Partial: below the part's capacity). A full on a buffer spot is
// not one; it goes out oldest first from where it stands. Nil when node is not
// a home, no spot qualifies, or the loader's
// Clear partials is off (Loader.NoClearPartials): its board never asks for the
// clear. Pinned by TestStampBins_ClearPartialsOff.
func bufferPartialFor(l *domain.Loader, node string, rows map[string]BoardBin) *domain.BufferPartial {
	if l.NoClearPartials() {
		return nil
	}
	if _, pinned := l.PayloadAt(domain.NodeID(node)); !pinned {
		return nil
	}
	home, ok := rows[node]
	if !ok || !home.Occupied || !home.Stocked || home.PayloadCode == "" {
		return nil
	}
	for _, pos := range l.Positions() {
		spot := string(pos.Node)
		if !pos.IsBuffer() || spot == node {
			continue
		}
		if row, ok := rows[spot]; ok && row.Occupied && row.PayloadCode == home.PayloadCode && row.Partial {
			return &domain.BufferPartial{Node: spot}
		}
	}
	return nil
}

// boardEmpties is the empties of the board's first unloader (consume, or a
// stage 2; in tile order) whose outbound group the list holds: per bin type a
// served press fills or one standing empty in the group, how many empties of
// it stand there; and the group's open spots. Nil when the board has no such loader.
// An empty is an occupied bin with no part that is not stocked; a bare cart is
// not one.
//
// With the group's line from the Edge's copy (groups), a type's row carries
// the group's want of it, and each wanted height has a row of its own: the
// empties of the type standing at exactly that height (NodeBinsRow.Layers),
// and the want. With no line, nothing more. A cart at 0 with no part (tops &
// bottoms) is counted under the type's tops & bottoms row (its height at 0)
// only, never in the type's empties: it is no stock of the type's level.
// Pinned by TestStampBins_Empties and TestStampBins_EmptiesWantsAndHeights.
func (s *StationService) boardEmpties(view *domain.OperatorStationView, outbound map[string][]string,
	rows map[string]BoardBin, groups []protocol.NodeBinsGroup) *domain.Empties {
	group := ""
	for _, tile := range view.Nodes {
		if !tile.Loader.ActsAsUnloader() || tile.Loader.LeavesBare {
			continue
		}
		if _, ok := outbound[tile.Loader.OutboundDest]; ok {
			group = tile.Loader.OutboundDest
			break
		}
	}
	if group == "" {
		return nil
	}
	have := map[string]int{}
	for _, row := range view.Serves {
		if row.Role == string(protocol.ClaimRoleProduce) && row.Carrier != "" {
			have[row.Carrier] += 0
		}
	}
	var line *protocol.NodeBinsGroup
	for i := range groups {
		if groups[i].Group == group {
			line = &groups[i]
		}
	}
	type height struct {
		binType string
		layers  int
	}
	atHeight := map[height]int{}
	open := 0
	for _, member := range outbound[group] {
		row, ok := rows[member]
		switch {
		case !ok:
		case !row.Occupied:
			open++
		case row.PayloadCode == "" && !row.Stocked && !row.Bare && row.BinTypeCode != "":
			if row.CarrierState() == protocol.CarrierTopsAndBottoms {
				atHeight[height{row.BinTypeCode, 0}]++
				continue
			}
			have[row.BinTypeCode]++
			if layers, ok := row.Layers(); ok {
				atHeight[height{row.BinTypeCode, layers}]++
			}
		}
	}
	wants := map[string]*int{}
	var heights []domain.EmptiesRow
	if line != nil {
		for _, w := range line.Wants {
			want := w.Want
			if w.Layers == nil {
				wants[w.BinType] = &want
				have[w.BinType] += 0
				continue
			}
			layers := *w.Layers
			heights = append(heights, domain.EmptiesRow{BinType: w.BinType, Layers: &layers,
				Have: atHeight[height{w.BinType, layers}], Want: &want, Spots: open})
			have[w.BinType] += 0
		}
	}
	out := &domain.Empties{Group: group, Rows: make([]domain.EmptiesRow, 0, len(have)+len(heights))}
	for binType, n := range have {
		out.Rows = append(out.Rows, domain.EmptiesRow{BinType: binType, Have: n, Want: wants[binType], Spots: open})
	}
	out.Rows = append(out.Rows, heights...)
	sort.SliceStable(out.Rows, func(i, j int) bool {
		a, b := out.Rows[i], out.Rows[j]
		if a.BinType != b.BinType {
			return a.BinType < b.BinType
		}
		if (a.Layers == nil) != (b.Layers == nil) {
			return a.Layers == nil
		}
		return a.Layers != nil && *a.Layers < *b.Layers
	})
	return out
}

// AssignmentAt is the group lines' assignment for the window at node, or nil:
// what the board's card lights, and what the sim operator taps.
func AssignmentAt(groups []protocol.NodeBinsGroup, node string) *domain.TileAssignment {
	if node == "" {
		return nil
	}
	for _, g := range groups {
		for _, a := range g.Assignments {
			if a.Node == node {
				out := &domain.TileAssignment{BinType: a.BinType, Group: a.Group, NoneShort: a.NoneShort}
				if a.Layers != nil {
					layers := *a.Layers
					out.Layers = &layers
				}
				return out
			}
		}
	}
	return nil
}

// withClaimPlaces adds to the watch list every process node, a station's or
// not (a process with no operator station is requested through the API and
// decided from the table like any other), and the places the claims of every
// process with a node on it name, across every live style, that an engine
// decision reads from the bins table (ListClaimWatchPlaces names each column
// and its reader): the produce markets, which Core answers as a group row
// with its members, the keep-staged spots, the staging nodes and the paired
// positions. Watch list only: no board draws them, so no station's own list
// carries them. Static between claim edits, never moved by a changeover; a
// claim edit that adds one is picked up when a reader finds it unwatched
// (InvalidateBinNodes) or the plant next moves.
func withClaimPlaces(all []string, rows []processes.Node, places map[int64][]string) []string {
	set := make(map[string]bool, len(all))
	for _, n := range all {
		set[n] = true
	}
	for _, n := range rows {
		if n.CoreNodeName == "" {
			continue
		}
		set[n.CoreNodeName] = true
		for _, m := range places[n.ProcessID] {
			set[m] = true
		}
	}
	return sortedNames(set)
}

// InvalidateBinNodes drops the held lists, so the next read rebuilds them (and,
// when the watched names moved, the engine publishes its list at once). For a
// reader that found a name it needs unwatched: a claim edit moves no
// generation the lists are keyed on.
func (s *StationService) InvalidateBinNodes() {
	s.binsMu.Lock()
	s.bins.loaded = false
	s.binsMu.Unlock()
}
