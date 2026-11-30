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

	// ── THE CENSUS AT BIRTH (§R.78) ───────────────────────────────────────
	//
	// A seed that ships pre-fragmented, or with no room to dig in, is a defect
	// in the spec and not a condition of the plant — see census.go for what the
	// rig cost before anything asked.
	//
	// A FROZEN BASELINE REPORTS INSTEAD OF REFUSING, and the findings are still
	// printed in full. A spec that a published measurement was taken on cannot be
	// corrected without invalidating the measurement, so the honest handling is to
	// say exactly what is wrong with it and let it run — not to fall silent, which
	// would let the defects be forgotten, and not to refuse, which would delete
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

	// ── THE A/B TWO-CONTAINER RULE ───────────────────────────────────────
	//
	// "If a process wants to run an A/B swap it needs at least two containers
	// in the system. Two nodes lineside holding the same part — it can't
	// function with less than 2." Paired positions are counted from the
	// claims' own geometry (see carrier_pairs.go); a frozen baseline reports
	// instead of refusing, same polarity as the census above.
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
	zonePositions := make(map[string]int, len(p.Zones))
	memberOf := map[string]string{} // a zone's position → the zone: one member of a group
	zoneLanes := make(map[string]int, len(p.Zones))
	for _, z := range p.Zones {
		addNode(z.Name, "zone")
		zoneLanes[z.Name] = len(z.Lanes)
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
			for _, s := range ln.Slots {
				addNode(s.Name, "slot")
				slotCount++
				if s.Depth <= 0 {
					add("slot %q in lane %q has non-positive depth %d", s.Name, ln.Name, s.Depth)
				}
			}
		}
		// Flat positions: slots parented by the zone itself. They count as slots
		// for the hierarchy check below — they ARE storage under an NGRP — but not
		// as lanes, which is the distinction a kanban turns on.
		for _, s := range z.Positions {
			addNode(s.Name, "position")
			slotCount++
			zonePositions[z.Name]++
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

	// loaderIdentities are SYNTHETIC loader-aggregate ids named by window_of claims
	// that are not themselves declared nodes — a multi-window loader with no physical
	// anchor node (the clean shape: its windows are its only nodes). Its demand-registry
	// entry keys on this label, so a demand may reference a loader identity even though
	// it is not a physical node. A window_of that DOES name a declared node is the
	// legacy anchor shape and is already a valid ref.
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
		for _, v := range strings.Split(s.ExpectedCATID, ",") {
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
		// NO SOURCE OR DESTINATION IS A LANE (owner, 2026-10-03). A need that
		// names a lane searches that lane only, so a bin put back anywhere else
		// in its group is one that need never finds. The same refusal as the
		// loader save check (service.ErrSourceIsALane); the Edge's save refuses
		// a lane on every leg (domain.CoreNodeKinds LegRefusal), the partial
		// destination included. Pinned by TestValidate_SourceKindRefusals.
		for _, leg := range []struct{ field, name string }{
			{"inbound_source", c.InboundSource}, {"outbound_destination", c.OutboundDestination},
			{"partial_destination", c.PartialDestination},
		} {
			if leg.name != "" && nodes[leg.name] == "lane" {
				add("%s: %s %q is a lane; a lane is not a source — name its group", where, leg.field, leg.name)
			}
		}
		// Nor one member of a group, where Core picks (claimrules.CorePicks: a
		// line's source, its outbound destination and its partial destination,
		// the rule the Edge's save asks too). Core picks a group's member
		// (owner, 2026-11-11), a loader's window, home or buffer slot included
		// (owner, 2026-11-28 19:22). A loader claim keeps the loader's own
		// rules. Pinned by the shared save-rules golden's group_member_* and
		// loader_home_member_* rows (TestSaveRules_CoresColumn).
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
		// ── WHAT THE CLAIM'S TYPE REQUIRES AND FORBIDS: THE SHARED TABLE ─────
		//
		// The per-type field rules are the one table Core and the Edge's save
		// both read (shared/claimrules; the owner's ruling, brief M, 2026-11-28:
		// unify and extract). This checker keeps its own sentences and the
		// checks the table cannot say: node kinds and lanes, the cross-field
		// rules below, the spec-only fields, the loader's own rules.
		//
		// A type with no row is refused by name, as the Edge refuses it, and so
		// is the retired "simple" (the Edge's upsert allowlist rejects it too;
		// it survives only as a runtime downgrade descriptor).
		//
		// MANUAL_SWAP IS THE NAMED EXCEPTION (the owner's ruling: it stays one
		// for now). The Edge's save refuses it as not configurable (a loader is
		// Core-owned topology); here it is a loader claim, and its rules are
		// the loader's own further down (an outbound destination unless a
		// dedicated produce home, no marks, no key route), not the table's
		// manual_swap row. Pinned by the golden's manual_swap rows, whose core
		// column takes the claims the Edge refuses.
		//
		// The golden (shared/saverules, this side TestSaveRules_CoresColumn)
		// holds this checker's answer for every type beside the Edge save's.
		// Where they still part: the manual_swap exception, and the Edge store's
		// own holds (D4).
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
			// out, then fetches the new one from its source, the Edge's save rule
			// shingo-edge domain SingleRobotStagingRefusal; brief M answer 2).
			switch {
			case (c.InboundStaging == "") != (c.OutboundStaging == ""):
				add("%s: single_robot requires inbound_staging and outbound_staging (distinct nodes), or neither (No staging)", where)
			case c.InboundStaging == "" && c.KeepStagedNode != "":
				add("%s: single_robot with no staging fetches from keep_staged_node %q and needs a staging node; set inbound_staging and outbound_staging", where, c.KeepStagedNode)
			case c.InboundStaging == "" && c.InboundSource == "":
				add("%s: single_robot with no staging fetches the new bin from its inbound_source, and none is set", where)
			}
			if c.InboundStaging != "" && c.InboundStaging == c.OutboundStaging {
				add("%s: single_robot inbound_staging and outbound_staging must be DISTINCT nodes (got %q for both — new + old bins collide)", where, c.InboundStaging)
			}
		case protocol.SwapModeTwoRobot:
			if c.InboundStaging == "" {
				switch src := c.InboundSource; {
				case src == "":
					add("%s: two_robot with no inbound_staging waits at its inbound_source, and none is set", where)
				case c.KeepStagedNode != "":
					add("%s: two_robot with no inbound_staging fetches from keep_staged_node %q and has nowhere to wait; set inbound_staging", where, c.KeepStagedNode)
				case nodes[src] == "lane":
					add("%s: two_robot with no inbound_staging waits at its inbound_source, which must be one node or a group; %q is a lane", where, src)
				}
			}
		}
		// ── WHO BRINGS THE NEXT CARRIER ─────────────────────────────────────
		//
		// Robot 2 bringing it is press-index choreography; nothing else has
		// two robots to swap between, and a spec that sets it on another mode
		// describes a cell that cannot exist. Asked of every claim, a loader's
		// and a type with no row included, by the table's answer for the field
		// (Forbidden on every row but the Index Swap's), as the Edge's
		// ValidateNodeClaim asks it; whether the value names a robot at all is
		// this checker's own question.
		if c.RefillBy != "" && !c.RefillBy.Valid() {
			add("%s: refill_by %q is not a robot that brings the next carrier (want one of %v)", where, c.RefillBy, protocol.RefillBys())
		} else if has, _ := c.tableHas(claimrules.RefillBy); has &&
			claimrules.Steady(protocol.ClaimRole(c.Role), mode)[claimrules.RefillBy] == claimrules.Forbidden {
			add("%s: refill_by %q applies to two_robot_press_index only", where, c.RefillBy)
		}
		// ── A TOOL CHANGE'S MARKS ───────────────────────────────────────────
		//
		// Every line mode a robot serves may mark positions; a manual_swap
		// loader has none to clear. A tool change holds the incoming carrier
		// until the operator's Tooling done: at the claim's inbound staging when
		// one is picked, else at its source (the owner's fifth answers,
		// af1ca3dd), so marks need no staging. The Edge's save answers the same
		// (shared/saverules, tool_change_marks_no_staging).
		if len(c.ChangeoverEvacNodes) > 0 && c.IsLoader() {
			add("%s: changeover_evac_nodes applies to a line a robot serves; a manual_swap loader has no positions to clear", where)
		}
		// ── A MARKED NODE MUST BE ONE THIS CLAIM HOLDS ─────────────────────
		//
		// The marks name core nodes. A node the claim does not hold is not an
		// unlikely configuration, it is a reference to nothing — and the
		// clearance it asks for silently never happens, which is the failure
		// mode hardest to notice on a sim. Same rule the Edge's
		// ValidateNodeClaim applies; stated here too because a spec is written
		// long before an Edge sees it.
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
		// ── A CARRY-OVER OUT AND BACK NEEDS SOMEWHERE TO STEP OUT TO ────────
		//
		// Out and back walks a marked position's bin, when its part stays, to
		// the claim's outbound staging and back after Tooling done. With none
		// named the plan falls back to Fresh bin and nobody is told, so the
		// spec is refused by name, as both of the Edge's save doors refuse it
		// (the owner's eighth answers; shared/saverules, out_and_back_blank).
		if c.ChangeoverCarryoverDisposition == "outbound_staging" && c.OutboundStaging == "" {
			add("%s: changeover_carryover_disposition is Out and back with no \"Out and back to\": name the outbound staging the bin steps out to", where)
		}
		// ── KEY ROUTE ───────────────────────────────────────────────────────
		//
		// Shape only. The POINTS are deliberately not resolved against the
		// scenario's nodes: a key route names points in the vendor's MAP, which
		// is a superset of the nodes Shingo gave jobs to, and a corridor
		// waypoint is the feature's primary use. Refusing a spec because a
		// waypoint is not a node is the exact mistake the Edge validator was
		// just corrected for; the sim has no map to check against at all.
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
		// Keep staged is a switch on the inbound staging (owner, 2026-11-28;
		// claimrules.KeptSpotRefused, the rule the Edge's save asks too): the
		// spare stands on the claim's inbound staging, so a claim that keeps
		// one names that node. A loader claim keeps the loader's own rules.
		if !c.IsLoader() && claimrules.KeptSpotRefused(c.KeepStagedNode, c.InboundStaging) {
			add("%s: keep_staged_node %q is not this claim's inbound staging (%q): keep staged keeps its spare there",
				where, c.KeepStagedNode, c.InboundStaging)
		}
		if c.OutboundStaging != "" && !ref(c.OutboundStaging) {
			add("%s: unknown outbound_staging %q", where, c.OutboundStaging)
		}
		// manual_swap needs an outbound destination (claims.go enforces this) —
		// EXCEPT a dedicated home, which must not have one.
		//
		// A produce loader pushes every carrier it fills to its OutboundDestination:
		// createLoaderOutbound fires unconditionally at the tail of LoadBin. For a
		// dedicated_positions loader whose LINE swaps directly against the home,
		// that push is wrong — the carrier is supposed to sit on its home until the
		// line's supply leg comes for it (Springfield: `complex SMN_016 -> ALN_002`,
		// with no L2 move anywhere in the chain). Springfield's loader 7 expresses
		// that by leaving the destination blank.
		//
		// PRODUCE ONLY. The consume side is the opposite and still needs one: an
		// unloader receives direct from the press and sends its drained carriers OUT,
		// to a node group — Springfield's loader 9 outbounds to SMN_BUF_100, an NGRP.
		// Exempting on home_of alone would have let an unloader declare no
		// destination and silently have nowhere to put what it drains.
		//
		// Requiring one unconditionally made that shape inexpressible here. Given a
		// destination to satisfy this rule, the loader shuffles carriers straight
		// back off the homes — pointed into its own pool it ping-pongs
		// (`move PLK_H1 -> PLK_H2`, `move PLK_B2 -> PLK_B1`) and the homes stand
		// empty while the pool sources from buffers; pointed at a market it drains
		// the loop outright. Either way the plant cannot model a dedicated loader
		// feeding a line, which is the shape the park side exists to serve.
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
	stationTags := map[string]bool{}
	for _, rp := range p.ReportingPoints {
		stationTags[rp.TagName] = true
	}
	for _, sc := range p.StationCounters {
		if !processes[sc.Process] {
			add("station counter %q references unknown process %q", sc.TagName, sc.Process)
		}
		if sc.TagName == "" {
			add("station counter on process %q needs tag_name", sc.Process)
		} else if stationTags[sc.TagName] {
			add("station counter tag %q is already read by a reporting point or another station counter", sc.TagName)
		}
		stationTags[sc.TagName] = true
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
	// EVERY DECLARED STATION MUST BE BUILDABLE, and this is the reverse of the
	// check above rather than a restatement of it.
	//
	// seed_edge creates operator_stations from cell_configs and from claims that
	// pin their own window. A name that appears in `operator_stations` and in
	// neither of those is declared and never created: the node that would render
	// on it keeps operator_station_id NULL and every surface bound to that
	// station is unreachable, silently. UNLOADER-B-OPS was in exactly that state,
	// so nothing bound to it rendered and no run noticed (N3, sim 2026-08-24).
	for _, s := range p.OperatorStations {
		if !builtStations[s] {
			add("operator station %q is declared but nothing builds it — add a cell_config for "+
				"its process, or pin a claim to it with operator_station; a station that is not "+
				"created binds no node and renders nothing", s)
		}
	}

	// --- payload parity (G6): every payload must have both a producer and a consumer ---
	// Producers are produce claims with an outbound_destination (sends material to a
	// market). Consumers are consume claims with an inbound_source (pulls material from
	// a market). manual_swap nodes are included — they're legitimate producers (loaders)
	// and consumers (unloaders) in the material flow.
	type payloadFlow struct{ produce, consume int }
	flowByPayload := make(map[string]*payloadFlow)
	for i, c := range p.Claims {
		// A LOADER THAT NAMES NO PAYLOAD. An unloader's shared window may name
		// none: the second stage of a two-stage unloader is fed an empty carrier
		// directly by stage 1, has nothing to pull and no part to name, so it is
		// in no payload's flow and parity has nothing to say about it. Counting
		// it as a consumer of payload "" refused the shape the Edge allows
		// (TestValidate_AZeroPayloadUnloaderIsAllowed). A LOADER still needs a
		// payload, because it is what the loader loads; that is said as its own
		// finding rather than as parity on "". A dedicated position (home_of) is
		// one payload by definition and stays under parity.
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
			// A dedicated home produces without an outbound: the line's swap lifts the
			// carrier off it. Counting only claims that push meant such a loader read as
			// "not a producer", and its payload as consumed-but-never-produced.
			if c.Role == "produce" && (c.OutboundDestination != "" || c.HomeOf != "") {
				fl.produce++
			}
			// The mirror of the produce case above. An unloader can receive DIRECT from
			// the cell it serves and name no inbound source at all — Springfield's
			// loader 9 is exactly that: blank inbound_source, outbound_dest to the node
			// group SMN_BUF_100. Counting only claims that name an inbound made such an
			// unloader invisible as a consumer, so its payload read as produced-but-
			// never-consumed and the plant was refused for a shape the plant actually runs.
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

	// ── Kanbans ────────────────────────────────────────────────────
	//
	// MIRRORS THE SAVE-TIME REFUSALS, one for one. A spec that can declare a
	// configuration the settings modal refuses would seed a plant nobody could
	// then edit — the first save of an untouched screen would come back with a
	// reason, and the operator would be right to read it as a bug.
	//
	// Only the refusals. The two save-time WARNINGS (a level filling every
	// position, a supported position with no carrier types) stay warnings there
	// and are absent here: a seed is allowed to be in a state a plant is allowed
	// to be in.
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
		} else {
			// FLAT, because the save-time rule is flat. A lane means a carrier can
			// be buried, and a level counted over buried carriers is a number whose
			// meaning changes with what is parked in front of it.
			if zoneLanes[mg.Group] > 0 {
				add("kanban %q has %d lane(s); a kanban is flat — declare its slots as positions",
					mg.Group, zoneLanes[mg.Group])
			}
			if zonePositions[mg.Group] == 0 {
				add("kanban %q has no positions to hold a level in", mg.Group)
			}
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
