package plantspec

import (
	"fmt"
	"slices"
	"strings"

	"shingo/protocol"
	"shingo/shared/claimrules"
)

// Validate checks the spec for the mistakes that silently break the demo:
// dangling node references, swap claims missing staging, no LANE/NGRP storage
// hierarchy, payloads with an unknown bin type. It returns ALL problems found
// (joined) rather than the first, so a spec author fixes them in one pass.
func (p *Plant) Validate() error {
	var errs []string
	add := func(format string, args ...any) { errs = append(errs, fmt.Sprintf(format, args...)) }

	// The census at birth (census.go): a seed that ships pre-fragmented, or with
	// no room to dig in, is a defect in the spec. A frozen baseline prints its
	// findings in full and runs, since a spec a published measurement was taken
	// on cannot be corrected without invalidating it, and refusing would delete
	// the comparison the number exists for.
	if census := p.CensusAtBirth(); !census.Clean() {
		if p.BaselineFrozenAt != "" {
			for _, f := range census.Findings() {
				fmt.Printf("plantspec: KNOWN SEED DEFECT (frozen as a baseline by %s, not corrected on "+
					"purpose): %s\n", p.BaselineFrozenAt, f)
			}
		} else {
			errs = append(errs, census.Findings()...)
		}
	}

	// The A/B two-container rule: a process running an A/B swap needs at least
	// two containers of the part in the system. Paired positions are counted from
	// the claims' own geometry (carrier_pairs.go); a frozen baseline reports
	// instead of refusing, as for the census above.
	if cp := p.CarrierPairsAtBirth(); !cp.Clean() {
		if p.BaselineFrozenAt != "" {
			for _, f := range cp.Findings() {
				fmt.Printf("plantspec: KNOWN SEED DEFECT (frozen as a baseline by %s, not corrected on "+
					"purpose): %s\n", p.BaselineFrozenAt, f)
			}
		} else {
			errs = append(errs, cp.Findings()...)
		}
	}

	if strings.TrimSpace(p.StationUID) == "" {
		add("station_uid is required")
	}

	// --- bin types + payloads ---
	binTypes := toSet(p.BinTypes)
	familyCodes := map[string]bool{}
	familyOfType := map[string]string{}
	for _, f := range p.CarrierFamilies {
		if familyCodes[f.Code] {
			add("carrier family %q is declared twice", f.Code)
		}
		familyCodes[f.Code] = true
		for _, t := range f.Types {
			if !binTypes[t] {
				add("carrier family %q names unknown bin type %q", f.Code, t)
			}
			if other, ok := familyOfType[t]; ok && other != f.Code {
				add("bin type %q is in two families, %q and %q", t, other, f.Code)
			}
			familyOfType[t] = f.Code
		}
	}
	checkAdmits := func(s Slot) {
		for _, code := range s.Admits {
			switch {
			case familyCodes[code] && binTypes[code]:
				add("slot %q admits %q, which is both a bin type and a carrier family", s.Name, code)
			case !familyCodes[code] && !binTypes[code]:
				add("slot %q admits %q, which is no bin type and no carrier family", s.Name, code)
			}
		}
	}
	for _, z := range p.Zones {
		for _, s := range z.Positions {
			checkAdmits(s)
		}
		for _, l := range z.Lanes {
			for _, s := range l.Slots {
				checkAdmits(s)
			}
		}
	}
	if len(binTypes) == 0 {
		add("at least one bin_type is required")
	}
	payloads := make(map[string]bool, len(p.Payloads))
	for _, pl := range p.Payloads {
		if pl.Code == "" {
			add("payload with empty code")
			continue
		}
		if payloads[pl.Code] {
			add("duplicate payload code %q", pl.Code)
		}
		payloads[pl.Code] = true
		switch {
		case pl.NoBinType && pl.BinType != "":
			add("payload %q says no_bin_type and names bin_type %q; it is one or the other", pl.Code, pl.BinType)
		case pl.NoBinType:
		case pl.BinType == "" || !binTypes[pl.BinType]:
			add("payload %q references unknown bin_type %q", pl.Code, pl.BinType)
		}
		if pl.UOPCapacity <= 0 {
			add("payload %q has non-positive uop_capacity %d", pl.Code, pl.UOPCapacity)
		}
	}
	for code, size := range p.CarrierSizes {
		if !binTypes[code] {
			add("carrier_sizes names %q, which is not a bin_type", code)
		}
		if size.WidthIn <= 0 || size.LengthIn <= 0 || size.HeightIn < 0 {
			add("carrier_sizes %q: width_in and length_in must be above 0 and height_in not below it (a type with no footprint has no entry)", code)
		}
	}

	// --- node-name universe: zones, lanes, slots, stations ---
	nodes := make(map[string]string) // name → kind (for duplicate detection + messages)
	addNode := func(name, kind string) {
		if name == "" {
			add("%s with empty name", kind)
			return
		}
		if prev, ok := nodes[name]; ok {
			add("duplicate node name %q (%s and %s)", name, prev, kind)
		}
		nodes[name] = kind
	}

	laneCount, slotCount := 0, 0
	zoneSlots := make(map[string]int, len(p.Zones)) // a zone's positions and its lanes' slots
	memberOf := map[string]string{}                 // a zone's position → the zone: one member of a group
	for _, z := range p.Zones {
		addNode(z.Name, "zone")
		// A lane is never without a mark: the store refuses a lane whose group
		// has no wait point (nodes.ErrLaneUnmarked), so a plant that has one
		// would validate and then fail its seed. A zone of positions only needs
		// none.
		if len(z.Lanes) > 0 && !hasWaitPoint(z.WaitPoints) {
			add("zone %q has %d lane(s) and no wait_points; a lane needs a waiting spot beside its group", z.Name, len(z.Lanes))
		}
		for _, ln := range z.Lanes {
			addNode(ln.Name, "lane")
			laneCount++
			// A depth is one slot's place in its lane: the database refuses two
			// slots of a lane at one depth (migration v215), so a spec that has
			// them would validate and then fail its seed.
			// PIN: TestValidate_TwoSlotsOfALaneAtOneDepth
			atDepth := make(map[int]string, len(ln.Slots))
			for _, s := range ln.Slots {
				addNode(s.Name, "slot")
				slotCount++
				zoneSlots[z.Name]++
				if s.Depth <= 0 {
					add("slot %q in lane %q has non-positive depth %d", s.Name, ln.Name, s.Depth)
				}
				if prev, taken := atDepth[s.Depth]; taken {
					add("slots %q and %q in lane %q are both at depth %d; each slot of a lane has a depth of its own", prev, s.Name, ln.Name, s.Depth)
				}
				atDepth[s.Depth] = s.Name
			}
		}
		// Flat positions: slots parented by the zone itself. They count as slots
		// for the hierarchy check below — they ARE storage under an NGRP — but not
		// as lanes.
		for _, s := range z.Positions {
			addNode(s.Name, "position")
			slotCount++
			zoneSlots[z.Name]++
			memberOf[s.Name] = z.Name
			if s.Depth != 1 {
				add("position %q in zone %q has depth %d; a position hangs directly off the group, so nothing can be buried behind it and its depth is 1",
					s.Name, z.Name, s.Depth)
			}
		}
	}
	for _, st := range p.Stations {
		addNode(st.Name, "station")
	}
	if laneCount == 0 || slotCount == 0 {
		add("storage hierarchy missing: need at least one zone → lane → slot (threshold replenishment only sees nodes under a LANE/NGRP parent)")
	}
	ref := func(name string) bool { _, ok := nodes[name]; return ok }
	kanbans := make(map[string]bool, len(p.Kanbans))
	for _, mg := range p.Kanbans {
		kanbans[mg.Group] = true
	}

	// loaderIdentities are synthetic loader-aggregate ids named by window_of
	// claims that are not declared nodes: a multi-window loader with no anchor
	// node, its windows its only nodes. Its demand-registry entry keys on this
	// label, so a demand may name it. A window_of naming a declared node (the
	// anchor shape) is already a valid ref.
	loaderIdentities := map[string]bool{}
	for _, c := range p.Claims {
		if c.WindowOf != "" && !ref(c.WindowOf) {
			loaderIdentities[c.WindowOf] = true
		}
		// HomeOf names a dedicated_positions loader identity the same way WindowOf
		// names a shared_window one — a demand may key on it even when it is not a
		// declared physical node (the synthetic clean shape).
		if c.HomeOf != "" && !ref(c.HomeOf) {
			loaderIdentities[c.HomeOf] = true
		}
	}

	// --- per-loader settings ---
	// A bare marker is not declared here: it derives from each cart's own type
	// at a stage-1 CLEAR (bins.EnsureBareMarkerTx), so a fixture cannot name one.
	for name := range p.LoaderSettings {
		if !ref(name) && !loaderIdentities[name] {
			add("loader_settings names %q, which is neither a node nor a window_of/home_of loader", name)
		}
	}

	// --- edge processes / styles / operator stations ---
	processes := make(map[string]bool)
	for _, pr := range p.Processes {
		if pr.Name == "" {
			add("process with empty name")
			continue
		}
		processes[pr.Name] = true
	}
	styles := make(map[string]bool)
	styleProcess := make(map[string]string)
	for _, s := range p.Styles {
		if s.Name == "" {
			add("style with empty name")
			continue
		}
		styles[s.Name] = true
		styleProcess[s.Name] = s.Process
		if !processes[s.Process] {
			add("style %q references unknown process %q", s.Name, s.Process)
		}
		if !payloads[s.Payload] {
			add("style %q references unknown payload %q", s.Name, s.Payload)
		}
	}
	opStations := toSet(p.OperatorStations)

	// Each process's ActiveStyle must be one of its own styles — without it
	// findActiveClaim returns nil and the node's ticks are dropped (no
	// reorder/relief, no orders). Empty = the process never runs (warned).
	for _, pr := range p.Processes {
		if pr.ActiveStyle == "" {
			add("process %q has no active_style — its nodes will never tick", pr.Name)
			continue
		}
		if !styles[pr.ActiveStyle] {
			add("process %q active_style %q is not a defined style", pr.Name, pr.ActiveStyle)
		} else if styleProcess[pr.ActiveStyle] != pr.Name {
			add("process %q active_style %q belongs to process %q", pr.Name, pr.ActiveStyle, styleProcess[pr.ActiveStyle])
		}
	}
	for _, pr := range p.Processes {
		for _, code := range pr.Parts {
			if !payloads[code] {
				add("process %q parts names unknown payload %q", pr.Name, code)
			}
		}
	}
	// A pin is the CATID values the PLC reports for the style's part: integers,
	// comma-separated. Anything else never matches a read.
	for _, s := range p.Styles {
		if s.ExpectedCATID == "" {
			continue
		}
		for v := range strings.SplitSeq(s.ExpectedCATID, ",") {
			if v = strings.TrimSpace(v); v == "" || strings.Trim(v, "0123456789") != "" {
				add("style %q expected_catid %q is not a comma-separated list of integers", s.Name, s.ExpectedCATID)
				break
			}
		}
	}

	// --- bins ---
	for _, b := range p.Bins {
		if b.Name == "" {
			add("bin with empty name")
		}
		if !ref(b.Slot) {
			add("bin %q sits at unknown node %q", b.Name, b.Slot)
		}
		if b.Payload != "" && !payloads[b.Payload] {
			add("bin %q has unknown payload %q", b.Name, b.Payload)
		}
		if b.BinType != "" && !binTypes[b.BinType] {
			add("bin %q has unknown bin_type %q", b.Name, b.BinType)
		}
	}

	// --- claims (the critical topology) ---
	for i, c := range p.Claims {
		where := fmt.Sprintf("claim[%d] %s/%s", i, c.CoreNode, c.Style)
		if !ref(c.CoreNode) {
			add("%s: unknown core_node %q", where, c.CoreNode)
		}
		if c.Style != "" && !styles[c.Style] {
			add("%s: unknown style %q", where, c.Style)
		}
		if c.Role != "produce" && c.Role != "consume" {
			add("%s: role must be produce|consume, got %q", where, c.Role)
		}
		if c.Payload != "" && !payloads[c.Payload] {
			add("%s: unknown payload %q", where, c.Payload)
		}
		for _, ap := range c.AllowedPayloads {
			if !payloads[ap] {
				add("%s: unknown allowed payload %q", where, ap)
			}
		}
		if c.InboundSource != "" && !ref(c.InboundSource) {
			add("%s: unknown inbound_source %q", where, c.InboundSource)
		}
		if c.OutboundDestination != "" && !ref(c.OutboundDestination) {
			add("%s: unknown outbound_destination %q", where, c.OutboundDestination)
		}
		if c.PartialDestination != "" && !ref(c.PartialDestination) {
			add("%s: unknown partial_destination %q", where, c.PartialDestination)
		}
		if c.PartialDestination != "" && c.Role != "produce" {
			add("%s: partial_destination is a produce claim's; a %s claim has no unfinished carrier to route", where, c.Role)
		}
		// No source or destination is a lane: a need naming a lane searches that
		// lane only, so a bin put back elsewhere in its group is never found. The
		// loader save check refuses it too (service.ErrSourceIsALane), and the
		// Edge's save on every leg (domain.CoreNodeKinds LegRefusal).
		// PIN: TestValidate_SourceKindRefusals
		for _, leg := range []struct{ field, name string }{
			{"inbound_source", c.InboundSource}, {"outbound_destination", c.OutboundDestination},
			{"partial_destination", c.PartialDestination},
		} {
			if leg.name != "" && nodes[leg.name] == "lane" {
				add("%s: %s %q is a lane; a lane is not a source — name its group", where, leg.field, leg.name)
			}
		}
		// Nor one member of a group where Core picks (claimrules.CorePicks: a
		// line's source, outbound destination and partial destination, as the
		// Edge's save asks): Core picks a group's member, a loader's window, home
		// or buffer slot included. A loader claim keeps the loader's own rules.
		// PIN: TestSaveRules_CoresColumn (its group_member_* and loader_home_member_* rows)
		for _, leg := range []struct {
			field claimrules.Field
			name  string
		}{
			{claimrules.InboundSource, c.InboundSource}, {claimrules.OutboundDestination, c.OutboundDestination},
			{claimrules.PartialDestination, c.PartialDestination},
		} {
			if g := memberOf[leg.name]; g != "" && !c.IsLoader() && claimrules.CorePicks(leg.field) {
				add("%s: %s %q is one member of group %q; Core picks a group's member: name the group",
					where, leg.field, leg.name, g)
			}
		}
		// A CONSUMER'S FULLS DO NOT COME FROM A KANBAN. A kanban
		// refuses a carrier holding a part (binresolver.ResolveStore's empties-only
		// refusal), so a full could be drawn from it and never put back. The same
		// refusal as service.ErrFullsFromAKanban.
		if c.Role == "consume" && c.InboundSource != "" && kanbans[c.InboundSource] {
			add("%s: inbound_source %q is a kanban; a consumer's fulls cannot come from it",
				where, c.InboundSource)
		}
		if c.PairedCoreNode != "" && !ref(c.PairedCoreNode) {
			add("%s: unknown paired_core_node %q", where, c.PairedCoreNode)
		}
		// The per-type field rules are the one table Core and the Edge's save both
		// read (shared/claimrules); this checker adds what it cannot say (node
		// kinds, cross-field rules, the loader's rules). A type with no row is
		// refused by name, as is the retired "simple"; manual_swap is a loader
		// claim here, held to the loader's rules, where the Edge's save refuses it.
		// PIN: TestSaveRules_CoresColumn (the golden's manual_swap rows)
		mode := protocol.SwapMode(c.SwapMode)
		switch {
		case mode == protocol.SwapModeSimple:
			add("%s: swap_mode \"simple\" is retired; use single_robot / two_robot / two_robot_press_index / sequential, or a Core-owned manual_swap loader", where)
		case c.IsLoader():
		case !claimrules.HasRow(mode):
			add("%s: swap_mode %q is no swap type; use single_robot / two_robot / two_robot_press_index / sequential, or a Core-owned manual_swap loader", where, c.SwapMode)
		default:
			for _, f := range c.typeRowFindings() {
				add("%s: %s", where, f)
			}
		}
		// The cross-field rules of a type, which no per-field table can say,
		// so a spec that validates should not strand at dispatch.
		switch mode {
		case protocol.SwapModeSingleRobot:
			// Both stagings, or neither (No staging: one robot takes the old bin
			// out, then fetches the new one from its source; the Edge's save rule,
			// shingo-edge domain SingleRobotStagingRefusal).
			switch {
			case (c.InboundStaging == "") != (c.OutboundStaging == ""):
				add("%s: single_robot requires inbound_staging and outbound_staging (distinct nodes), or neither (No staging)", where)
			case c.InboundStaging == "" && c.KeepStagedNode != "":
				add("%s: single_robot with no staging fetches from keep_staged_node %q and needs a staging node; set inbound_staging and outbound_staging", where, c.KeepStagedNode)
			}
			if c.InboundStaging != "" && c.InboundStaging == c.OutboundStaging {
				add("%s: single_robot inbound_staging and outbound_staging must be DISTINCT nodes (got %q for both — new + old bins collide)", where, c.InboundStaging)
			}
		case protocol.SwapModeTwoRobot:
			if c.InboundStaging == "" {
				switch src := c.InboundSource; {
				case c.KeepStagedNode != "":
					add("%s: two_robot with no inbound_staging fetches from keep_staged_node %q and has nowhere to wait; set inbound_staging", where, c.KeepStagedNode)
				case nodes[src] == "lane":
					add("%s: two_robot with no inbound_staging waits at its inbound_source, which must be one node or a group; %q is a lane", where, src)
				}
			}
		}
		// Who brings the next carrier: robot 2 bringing it is press-index
		// choreography, so another mode setting it describes a cell that cannot
		// exist. Every claim is asked, by the table's answer for the field
		// (Forbidden on every row but the Index Swap's), as the Edge's
		// ValidateNodeClaim asks; whether the value names a robot is this checker's.
		if c.RefillBy != "" && !c.RefillBy.Valid() {
			add("%s: refill_by %q is not a robot that brings the next carrier (want one of %v)", where, c.RefillBy, protocol.RefillBys())
		} else if has, _ := c.tableHas(claimrules.RefillBy); has &&
			claimrules.Steady(protocol.ClaimRole(c.Role), mode)[claimrules.RefillBy] == claimrules.Forbidden {
			add("%s: refill_by %q applies to two_robot_press_index only", where, c.RefillBy)
		}
		// A tool change's marks: every line mode a robot serves may mark
		// positions; a manual_swap loader has none to clear. The incoming carrier
		// waits for Tooling done at the inbound staging if one is picked, else at
		// its source, so marks need no staging, as the Edge's save answers
		// (shared/saverules, tool_change_marks_no_staging).
		if len(c.ChangeoverEvacNodes) > 0 && c.IsLoader() {
			add("%s: changeover_evac_nodes applies to a line a robot serves; a manual_swap loader has no positions to clear", where)
		}
		// A marked node must be one this claim holds: a node it does not hold is
		// a reference to nothing, and the clearance it asks for silently never
		// happens. The Edge's ValidateNodeClaim applies the same rule; a spec is
		// written long before an Edge sees it.
		held := map[string]bool{}
		for _, n := range c.Positions() {
			held[n] = true
		}
		seenMark := map[string]bool{}
		for _, node := range c.ChangeoverEvacNodes {
			if !held[node] {
				add("%s: changeover_evac_nodes marks %q, which is not one of this claim's nodes", where, node)
			}
			if seenMark[node] {
				add("%s: changeover_evac_nodes lists %q more than once", where, node)
			}
			seenMark[node] = true
		}
		// A carry-over out and back needs somewhere to step out to: it walks a
		// marked position's bin to the outbound staging and back after Tooling
		// done, and with none named the plan falls back to Fresh bin unannounced,
		// so it is refused by name, as both Edge save doors refuse it
		// (shared/saverules, out_and_back_blank).
		if c.ChangeoverCarryoverDisposition == "outbound_staging" && c.OutboundStaging == "" {
			add("%s: changeover_carryover_disposition is Out and back with no \"Out and back to\": name the outbound staging the bin steps out to", where)
		}
		// Key route: shape only. The points are not resolved against the
		// scenario's nodes: a key route names points in the vendor's map, a
		// superset of Shingo's nodes, and a corridor waypoint is its main use; the
		// sim has no map to check against.
		seenPoint := map[string]bool{}
		for _, pt := range c.KeyRoute {
			switch {
			case strings.TrimSpace(pt) == "":
				add("%s: key_route contains a blank point", where)
			case pt == "SELF_POSITION":
				add("%s: SELF_POSITION is never valid in a key route", where)
			case seenPoint[pt]:
				add("%s: key_route lists %q more than once", where, pt)
			}
			seenPoint[pt] = true
		}
		if len(c.KeyRoute) > 0 && c.IsLoader() {
			add("%s: key_route applies to robot-served claims; a manual_swap loader does not drive", where)
		}
		if c.KeyTask != "" && c.KeyTask != "load" && c.KeyTask != "unload" {
			add("%s: key_task must be \"load\", \"unload\", or empty; got %q", where, c.KeyTask)
		}
		// Any staging node that IS set must exist.
		if c.InboundStaging != "" && !ref(c.InboundStaging) {
			add("%s: unknown inbound_staging %q", where, c.InboundStaging)
		}
		// Keep staged is a switch on the inbound staging
		// (claimrules.KeptSpotRefused, the rule the Edge's save asks too): the
		// spare stands on the claim's inbound staging, so a claim that keeps
		// one names that node. A loader claim keeps the loader's own rules.
		if !c.IsLoader() && claimrules.KeptSpotRefused(c.KeepStagedNode, c.InboundStaging) {
			add("%s: keep_staged_node %q is not this claim's inbound staging (%q): keep staged keeps its spare there",
				where, c.KeepStagedNode, c.InboundStaging)
		}
		if c.OutboundStaging != "" && !ref(c.OutboundStaging) {
			add("%s: unknown outbound_staging %q", where, c.OutboundStaging)
		}
		// manual_swap needs an outbound destination, except a dedicated produce
		// home: a loader pushes every carrier it fills there, and a home's line
		// swaps directly against it. An unloader still needs one, to send its
		// drained carriers out.
		// Scar: plantspec-dedicated-home-forced-outbound
		if c.IsLoader() && c.OutboundDestination == "" && !(c.HomeOf != "" && c.Role == "produce") {
			add("%s: manual_swap requires outbound_destination", where)
		}
	}

	errs = append(errs, p.keepStagedFindings()...)

	// --- demands / reporting points / cell configs ---
	for _, d := range p.Demands {
		if !payloads[d.Payload] {
			add("demand references unknown payload %q", d.Payload)
		}
		if !ref(d.Node) && !loaderIdentities[d.Node] {
			add("demand for %q references unknown node %q", d.Payload, d.Node)
		}
	}
	for _, rp := range p.ReportingPoints {
		if rp.PLCName == "" || rp.TagName == "" {
			add("reporting point at %q needs plc_name and tag_name", rp.Node)
		}
		if !ref(rp.Node) {
			add("reporting point %s/%s references unknown node %q", rp.PLCName, rp.TagName, rp.Node)
		}
		if rp.Style != "" && !styles[rp.Style] {
			add("reporting point %s/%s references unknown style %q", rp.PLCName, rp.TagName, rp.Style)
		}
	}
	type plcTag struct{ plc, tag string }
	read, stylePLC, counterPLC := map[plcTag]bool{}, map[string]string{}, map[string]string{}
	for _, rp := range p.ReportingPoints {
		read[plcTag{rp.PLCName, rp.TagName}] = true
		stylePLC[rp.Style] = rp.PLCName
	}
	for _, s := range p.Styles {
		if plc := stylePLC[s.Name]; plc != "" {
			counterPLC[s.Process] = plc
		}
	}
	for _, sc := range p.StationCounters {
		on := plcTag{sc.PLCName, sc.TagName}
		if on.plc == "" {
			on.plc = counterPLC[sc.Process]
		}
		if !processes[sc.Process] {
			add("station counter %q references unknown process %q", sc.TagName, sc.Process)
		}
		if sc.TagName == "" {
			add("station counter on process %q needs tag_name", sc.Process)
		} else if read[on] {
			add("station counter tag %q is already read by a reporting point or another station counter", sc.TagName)
		}
		read[on] = true
		if len(sc.Nodes) == 0 {
			add("station counter %q counts no node", sc.TagName)
		}
		for _, n := range sc.Nodes {
			if !ref(n) {
				add("station counter %q references unknown node %q", sc.TagName, n)
			}
		}
	}
	builtStations := map[string]bool{}
	for _, cc := range p.CellConfigs {
		if !processes[cc.Process] {
			add("cell_config references unknown process %q", cc.Process)
		}
		if len(opStations) > 0 && !opStations[cc.Station] {
			add("cell_config references unknown operator station %q", cc.Station)
		}
		builtStations[cc.Station] = true
	}
	for _, c := range p.Claims {
		if c.OperatorStation != "" {
			builtStations[c.OperatorStation] = true
		}
	}
	// Every declared station must be buildable, the reverse of the check above:
	// seed_edge creates operator_stations from cell_configs and from claims that
	// pin their own window, so a name in `operator_stations` and in neither is
	// never created, and every surface bound to it is unreachable, silently.
	// Scar: plantspec-declared-station-never-built
	for _, s := range p.OperatorStations {
		if !builtStations[s] {
			add("operator station %q is declared but nothing builds it — add a cell_config for "+
				"its process, or pin a claim to it with operator_station; a station that is not "+
				"created binds no node and renders nothing", s)
		}
	}

	// --- payload parity: every payload must have both a producer and a consumer ---
	// Producers are produce claims with an outbound_destination (sends material to a
	// market). Consumers are consume claims with an inbound_source (pulls material from
	// a market). manual_swap nodes are included — they're legitimate producers (loaders)
	// and consumers (unloaders) in the material flow.
	type payloadFlow struct{ produce, consume int }
	flowByPayload := make(map[string]*payloadFlow)
	for i, c := range p.Claims {
		// An unloader's shared window may name no payload: a two-stage
		// unloader's second stage is fed an empty by stage 1 and has no part,
		// so parity has nothing to say about it. A loader still needs one (its
		// own finding); a dedicated position is one payload and stays under
		// parity. PIN: TestValidate_AZeroPayloadUnloaderIsAllowed
		if c.IsLoader() && c.Payload == "" && len(c.AllowedPayloads) == 0 && c.HomeOf == "" {
			if c.Role == "produce" {
				add("claim[%d] %s/%s: a loader needs at least one payload — only an unloader's window may declare none",
					i, c.CoreNode, c.Style)
			}
			continue
		}
		// EVERY PART THE CLAIM SERVES. A shared loader's parts are its allowed list
		// (the seeder's rule, seed_core.seedBinLoaders), so an unloader that takes
		// five parts is a consumer of all five.
		for _, code := range c.FlowPayloads() {
			fl := flowByPayload[code]
			if fl == nil {
				fl = &payloadFlow{}
				flowByPayload[code] = fl
			}
			// A dedicated home produces without an outbound: the line's swap lifts
			// the carrier off it, so it counts as a producer.
			if c.Role == "produce" && (c.OutboundDestination != "" || c.HomeOf != "") {
				fl.produce++
			}
			// The mirror: an unloader can receive direct from the cell it serves
			// and name no inbound source, so a window or a home counts as consuming.
			// Scar: plantspec-direct-unloader-not-a-consumer
			if c.Role == "consume" && (c.InboundSource != "" || c.WindowOf != "" || c.HomeOf != "") {
				fl.consume++
			}
		}
	}
	for code, fl := range flowByPayload {
		if fl.produce > 0 && fl.consume == 0 {
			add("payload %q has %d producer(s) but no consumer — market will fill and jam", code, fl.produce)
		}
		if fl.consume > 0 && fl.produce == 0 {
			add("payload %q has %d consumer(s) but no producer — consumers will starve", code, fl.consume)
		}
	}

	// Kanbans: mirrors the save-time refusals one for one, or a seed could declare what
	// the settings modal refuses. The save-time warnings (a level filling every
	// position, a supported position with no carrier types) stay warnings there:
	// a seed may be in any state a plant may be in.
	seenGroup := map[string]bool{}
	for _, mg := range p.Kanbans {
		if mg.Group == "" {
			add("kanban with empty group")
			continue
		}
		if seenGroup[mg.Group] {
			add("duplicate kanban %q", mg.Group)
		}
		seenGroup[mg.Group] = true

		if kind, ok := nodes[mg.Group]; !ok {
			add("kanban %q references unknown zone", mg.Group)
		} else if kind != "zone" {
			add("kanban %q names a %s; a kanban is a zone", mg.Group, kind)
		} else if zoneSlots[mg.Group] == 0 {
			// A level stands in the zone's positions or its lanes' slots.
			add("kanban %q has no positions to hold a level in", mg.Group)
		}
		// projectOrder no-ops on a blank StationID. A kanban with no supports
		// declares what it holds and needs none.
		if len(mg.Supports) > 0 && strings.TrimSpace(mg.Station) == "" {
			add("kanban %q has no station; its top-up orders would show on no board", mg.Group)
		}
		for family, pool := range mg.Pools {
			if pool < 0 {
				add("kanban %q has pool %d of %q; it cannot be negative", mg.Group, pool, family)
			}
			if !familyCodes[family] && !binTypes[family] {
				add("kanban %q has a pool of %q, which is no family and no bin type", mg.Group, family)
			}
		}
		seenSource := map[string]bool{}
		for _, src := range mg.Sources {
			if src == mg.Group {
				add("kanban %q names itself as a source", mg.Group)
			} else if kind, ok := nodes[src]; !ok || kind != "zone" {
				add("kanban %q sources from %q, which is not a declared zone", mg.Group, src)
			}
			if seenSource[src] {
				add("kanban %q lists source %q twice", mg.Group, src)
			}
			seenSource[src] = true
		}
		if len(mg.Levels) == 0 {
			add("kanban %q declares no levels", mg.Group)
		}
		seenType := map[string]bool{}
		for _, l := range mg.Levels {
			if l.BinType == "" || !binTypes[l.BinType] {
				add("kanban %q level references unknown bin_type %q", mg.Group, l.BinType)
				continue
			}
			if seenType[l.BinType] {
				add("kanban %q declares bin_type %q twice", mg.Group, l.BinType)
			}
			seenType[l.BinType] = true
			if l.Want < 0 {
				add("kanban %q wants %d of %q; a level cannot be negative", mg.Group, l.Want, l.BinType)
			}
		}
		for _, proc := range mg.Supports {
			if !processes[proc] {
				add("kanban %q supports unknown process %q", mg.Group, proc)
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("plantspec invalid (%d problem(s)):\n  - %s", len(errs), strings.Join(errs, "\n  - "))
	}
	return nil
}

// typeRowFindings is what the shared table refuses of a claim for its type,
// each finding naming its field by its wire name: every Required field the
// claim leaves blank, and, for a type whose row is enforced in full
// (claimrules.StrictModes), every Forbidden field it sets. The extent is the
// Edge's save's (ValidateNodeClaim at the API), read from the same list, so
// the two refuse the same fields of a type.
//
// A field the spec cannot declare (specless) is not asked, and neither is
// refill_by, whose rule in Validate asks the table for every claim in its own
// words.
func (c Claim) typeRowFindings() []string {
	mode := protocol.SwapMode(c.SwapMode)
	row := claimrules.Steady(protocol.ClaimRole(c.Role), mode)
	strict := slices.Contains(claimrules.StrictModes(), mode)
	var out []string
	for _, f := range claimrules.Fields() {
		has, spec := c.tableHas(f)
		if !spec || f == claimrules.RefillBy {
			continue
		}
		switch {
		case row[f] == claimrules.Required && !has:
			out = append(out, fmt.Sprintf("%s requires %s", mode, f))
		case row[f] == claimrules.Forbidden && has && strict:
			out = append(out, fmt.Sprintf("%s does not use %s; clear it", mode, f))
		}
	}
	return out
}

// specless are the shared table's fields a plant spec has no key for: the
// Edge's own settings of a claim, set on the Edge. The checker cannot ask the
// table about them, and says so here rather than reading each as blank.
var specless = map[claimrules.Field]bool{
	claimrules.LinesideSoftThreshold: true,
	claimrules.Sequence:              true,
	claimrules.ReuseCompatibleBins:   true,
	claimrules.CurtainRequired:       true,
	claimrules.StrictPack:            true,
	claimrules.PackTolerancePct:      true,
	claimrules.HoldLimit:             true,
	// The paired position's tool-change hold (owner's fifth answers, rule 2):
	// picked on the Edge's Tool change setting; no wire field, no spec key.
	claimrules.ChangeoverPairedStaging: true,
}

// tableHas maps the spec's claim onto a field of the shared table: whether
// the claim carries a value for it (the Edge's domain.ClaimInputHas rule: a
// non-empty string or list, a true flag, a non-zero number; the carry-over
// disposition's replace and refill_by's clearing robot are the defaults, not
// values), and whether the spec can say the field at all (spec false for a
// specless field, and for a field the table has and this map does not, which
// TestTableHas_IsTotal refuses).
func (c Claim) tableHas(f claimrules.Field) (has, spec bool) {
	if specless[f] {
		return false, false
	}
	switch f {
	case claimrules.InboundStaging:
		return c.InboundStaging != "", true
	case claimrules.OutboundStaging:
		return c.OutboundStaging != "", true
	case claimrules.PairedCoreNode:
		return c.PairedCoreNode != "", true
	case claimrules.OutboundDestination:
		return c.OutboundDestination != "", true
	case claimrules.InboundSource:
		return c.InboundSource != "", true
	case claimrules.PayloadCode:
		return c.Payload != "", true
	case claimrules.AllowedPayloadCodes:
		return len(c.AllowedPayloads) > 0, true
	case claimrules.ReorderPoint:
		return c.ReorderPoint != 0, true
	case claimrules.AutoReorder:
		return c.AutoReorder, true
	case claimrules.KeepStagedNode:
		return c.KeepStagedNode != "", true
	case claimrules.ChangeoverEvacNodes:
		return len(c.ChangeoverEvacNodes) > 0, true
	case claimrules.ChangeoverCarryoverDisposition:
		return c.ChangeoverCarryoverDisposition != "" && c.ChangeoverCarryoverDisposition != "replace", true
	case claimrules.RefillBy:
		return c.RefillBy.OrDefault() != protocol.RefillByClearingRobot, true
	case claimrules.AutoConfirm:
		return c.AutoConfirm, true
	case claimrules.AutoPush:
		return c.AutoPush, true
	case claimrules.KeyRoute:
		return len(c.KeyRoute) > 0, true
	case claimrules.KeyTask:
		return c.KeyTask != "", true
	case claimrules.PartialDestination:
		return c.PartialDestination != "", true
	}
	return false, false
}

func toSet(xs []string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		if x != "" {
			m[x] = true
		}
	}
	return m
}

// hasWaitPoint reports whether points names at least one point, blanks
// dropped as the store's parse drops them (nodes.ParseWaitPoints).
func hasWaitPoint(points []string) bool {
	for _, pt := range points {
		if strings.TrimSpace(pt) != "" {
			return true
		}
	}
	return false
}
