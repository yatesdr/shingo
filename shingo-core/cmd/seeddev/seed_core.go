package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"
	"time"

	"shingo/protocol"
	"shingocore/dispatch"
	"shingocore/domain"
	"shingocore/plantspec"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/demands"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
	"shingocore/store/registry"
)

// seedCore writes the plant's core (Postgres) topology through store accessors,
// in dependency order: node types → payloads + bin types → storage hierarchy
// (zone → lane → slot) + stations → bins (+ manifests) → node↔payload links →
// demand registry. Every create is existence-checked first, so it's idempotent.
//
// binIDByNode (caller-allocated) is filled with node-name → core bin id for
// every seeded bin, so seedEdge can bind a node's runtime active_bin_id to the
// bin physically at it (the loops only tick when a bin is bound).
func seedCore(db *store.DB, p *plantspec.Plant, binIDByNode map[string]int64) error {
	// --- node types (NGRP/LANE ship from migrations; ensure STOR + STATION) ---
	ngrpType, err := ensureNodeType(db, "NGRP", "Node Group", true)
	if err != nil {
		return err
	}
	laneType, err := ensureNodeType(db, "LANE", "Lane", true)
	if err != nil {
		return err
	}
	storType, err := ensureNodeType(db, "STOR", "Storage Slot", false)
	if err != nil {
		return err
	}
	stationType, err := ensureNodeType(db, "STATION", "Station", false)
	if err != nil {
		return err
	}

	// --- bin types + payloads (+ payload→bin-type links) ---
	binTypeIDs := make(map[string]int64)
	for _, bt := range p.BinTypes {
		id, err := ensureBinType(db, bt, p.CarrierRobotGroups[bt], p.CarrierSizes[bt])
		if err != nil {
			return err
		}
		binTypeIDs[bt] = id
	}
	for _, f := range p.CarrierFamilies {
		family, err := db.EnsureCarrierFamily(f.Code)
		if err != nil {
			return err
		}
		for _, code := range f.Types {
			if err := db.SetBinTypeFamily(binTypeIDs[code], family); err != nil {
				return err
			}
		}
	}
	payloadIDs := make(map[string]int64)
	for _, pl := range p.Payloads {
		id, err := ensurePayload(db, pl)
		if err != nil {
			return err
		}
		payloadIDs[pl.Code] = id
		if err := ensurePayloadTemplate(db, id, pl.Code); err != nil {
			return err
		}
		if btID, ok := binTypeIDs[pl.BinType]; ok {
			// The admin door's refusal, asked here too: this writes the rule at
			// store level, and a fixture must not seed a bare type into a rule.
			if err := service.CheckNoBareInPayloadRule(db, []int64{btID}); err != nil {
				return fmt.Errorf("link payload %s → bin type %s: %w", pl.Code, pl.BinType, err)
			}
			if err := db.SetPayloadBinTypes(id, []int64{btID}); err != nil {
				return fmt.Errorf("link payload %s → bin type %s: %w", pl.Code, pl.BinType, err)
			}
		}
	}

	// --- storage hierarchy: zone (NGRP) → lane (LANE) → slot (STOR, with depth) ---
	nodeIDs := make(map[string]int64) // node name → id (for parent links + bin placement)
	for _, z := range p.Zones {
		zID, err := ensureNode(db, z.Name, ptr(ngrpType), nil, z.Name, nil, true)
		if err != nil {
			return err
		}
		nodeIDs[z.Name] = zID
		// The zone's wait points, same MOVE-and-REMOVE rule as the lane mark
		// below, and refused outright if another zone already owns one of them.
		// Refusing at the SEED is half of the pair the read path deliberately
		// does not do: a person editing a spec can be told, and a robot already
		// standing at the point cannot.
		if points := dispatch.ParseWaitPoints(strings.Join(z.WaitPoints, ",")); len(points) > 0 {
			conflicts, err := dispatch.DuplicateWaitPointsAcrossGroups(db, zID, points)
			if err != nil {
				return fmt.Errorf("zone %s wait points: %w", z.Name, err)
			}
			if len(conflicts) > 0 {
				return fmt.Errorf("zone %s wait points: %s — a wait point is a physical place beside "+
					"ONE block of lanes, and a robot sent to another block's spot is standing in "+
					"somebody's aisle", z.Name, strings.Join(conflicts, "; "))
			}
			if err := db.SetNodeProperty(zID, dispatch.PropGroupWaitPoints, strings.Join(points, ",")); err != nil {
				return fmt.Errorf("zone %s wait points: %w", z.Name, err)
			}
		} else if err := db.DeleteNodeProperty(zID, dispatch.PropGroupWaitPoints); err != nil {
			return fmt.Errorf("zone %s clear stale wait points: %w", z.Name, err)
		}
		for _, ln := range z.Lanes {
			lnID, err := ensureNode(db, ln.Name, ptr(laneType), ptr(zID), z.Name, nil, true)
			if err != nil {
				return err
			}
			nodeIDs[ln.Name] = lnID
			// The lane's gate point is spec-owned: written every seed so an
			// edited spec can move it, and deleted (not written "") when the
			// spec names none, so a mark the spec dropped does not survive.
			// Scar: seeddev-lane-mark-survives-reseed
			if ln.GatePoint != "" {
				if err := db.SetNodeProperty(lnID, dispatch.PropLaneGatePoint, ln.GatePoint); err != nil {
					return fmt.Errorf("lane %s gate point: %w", ln.Name, err)
				}
			} else if err := db.DeleteNodeProperty(lnID, dispatch.PropLaneGatePoint); err != nil {
				return fmt.Errorf("lane %s clear stale gate point: %w", ln.Name, err)
			}
			for _, s := range ln.Slots {
				depth := s.Depth
				sID, err := ensureNode(db, s.Name, ptr(storType), ptr(lnID), z.Name, &depth, false)
				if err != nil {
					return err
				}
				nodeIDs[s.Name] = sID
			}
		}
		// Flat positions: STOR children of the zone, no lane between, the
		// shape a kanban has to be in (the save-time rules refuse a group
		// with lanes).
		for _, s := range z.Positions {
			depth := s.Depth
			sID, err := ensureNode(db, s.Name, ptr(storType), ptr(zID), z.Name, &depth, false)
			if err != nil {
				return err
			}
			nodeIDs[s.Name] = sID
		}
	}
	// --- what each slot admits, by type or by family, written per type ---
	for _, z := range p.Zones {
		slots := append([]plantspec.Slot(nil), z.Positions...)
		for _, ln := range z.Lanes {
			slots = append(slots, ln.Slots...)
		}
		for _, s := range slots {
			if len(s.Admits) == 0 {
				continue
			}
			var allowed []int64
			for _, code := range p.AdmitsTypes(s.Admits) {
				allowed = append(allowed, binTypeIDs[code])
			}
			if err := db.SetNodeBinTypes(nodeIDs[s.Name], allowed); err != nil {
				return fmt.Errorf("slot %s: %w", s.Name, err)
			}
			if err := db.SetNodeProperty(nodeIDs[s.Name], "bin_type_mode", "specific"); err != nil {
				return fmt.Errorf("slot %s: %w", s.Name, err)
			}
		}
	}
	// --- stations (line/press/weld/loader/unloader/staging/dest) ---
	for _, st := range p.Stations {
		id, err := ensureNode(db, st.Name, ptr(stationType), nil, st.Zone, nil, false)
		if err != nil {
			return err
		}
		nodeIDs[st.Name] = id
	}

	// --- bins (+ manifest for loaded ones) ---
	for _, b := range p.Bins {
		nodeID, ok := nodeIDs[b.Slot]
		if !ok {
			return fmt.Errorf("bin %s: slot %q not found among seeded nodes", b.Name, b.Slot)
		}
		btCode := b.BinType
		if btCode == "" && len(p.BinTypes) > 0 {
			btCode = p.BinTypes[0]
		}
		btID, ok := binTypeIDs[btCode]
		if !ok {
			return fmt.Errorf("bin %s: bin type %q not seeded", b.Name, btCode)
		}
		binID, created, err := ensureBin(db, b.Name, btID, nodeID)
		if err != nil {
			return err
		}
		binIDByNode[b.Slot] = binID
		// Re-asserted on every seed: the retrieve resolver finds only
		// available bins, and a re-seed may find a stale status.
		if err := db.UpdateBinStatus(binID, domain.BinStatusAvailable); err != nil {
			return fmt.Errorf("bin %s set available: %w", b.Name, err)
		}
		if created && b.Payload != "" {
			manifest := buildManifest(seedPartNumber(b.Payload))
			if err := db.SetBinManifest(binID, manifest, b.Payload, int(b.UOP)); err != nil {
				return fmt.Errorf("bin %s set manifest: %w", b.Name, err)
			}
			// producedAt becomes loaded_at, which FIFO retrieve orders by;
			// AgeS backdates it so a buried slot can be the oldest bin.
			producedAt := time.Now().UTC()
			if b.AgeS > 0 {
				producedAt = producedAt.Add(-time.Duration(b.AgeS) * time.Second)
			}
			if err := db.ConfirmBinManifest(binID, producedAt.Format(time.RFC3339)); err != nil {
				return fmt.Errorf("bin %s confirm manifest: %w", b.Name, err)
			}
		}
	}

	// --- node↔payload links: every claim's node accepts its payload ---
	//
	// Not a dedicated loader's position (home_of): its part is the pin on
	// the loader, and the loader door refuses a position whose node
	// restricts its parts beside it (LoaderService.checkPositionPayloads).
	for _, c := range p.Claims {
		nodeID, ok := nodeIDs[c.CoreNode]
		if !ok || c.HomeOf != "" {
			continue
		}
		if pid, ok := payloadIDs[c.Payload]; ok {
			if err := db.AssignPayloadToNode(nodeID, pid); err != nil {
				return fmt.Errorf("assign payload %s → node %s: %w", c.Payload, c.CoreNode, err)
			}
		}
		for _, ap := range c.AllowedPayloads {
			if pid, ok := payloadIDs[ap]; ok {
				if err := db.AssignPayloadToNode(nodeID, pid); err != nil {
					return fmt.Errorf("assign allowed payload %s → node %s: %w", ap, c.CoreNode, err)
				}
			}
		}
	}

	// --- the bin-loader aggregate first, then demand_registry derived from it ---
	// BuildDemandRegistryFromAggregate is production's derivation; it stamps
	// demand_registry.loader_id, by which the Edge resolves a synthetic loader.
	// Every Edge the plant names is enrolled first, claimed and named EDGE n in
	// Edges() order, as a person would on Stations; a re-seed finds it enrolled.
	// PIN: TestSeedCore_EnrollsEveryEdgeThePlantNames
	for i, stationID := range p.Edges() {
		if _, err := db.EnrollEdge(stationID, fmt.Sprintf("EDGE %d", i+1)); err != nil &&
			!errors.Is(err, registry.ErrAlreadyEnrolled) {
			return fmt.Errorf("enroll station %s: %w", stationID, err)
		}
	}

	if err := seedBinLoaders(db, p); err != nil {
		return fmt.Errorf("seed bin loaders: %w", err)
	}
	var entries []demands.RegistryEntry
	for _, stationID := range p.Edges() {
		got, err := db.BuildDemandRegistryFromAggregate(stationID)
		if err != nil {
			return fmt.Errorf("build demand registry from aggregate for %s: %w", stationID, err)
		}
		if len(got) > 0 {
			if _, err := db.SyncDemandRegistry(stationID, got); err != nil {
				return fmt.Errorf("sync demand registry for %s: %w", stationID, err)
			}
		}
		if stationID == p.Station() {
			entries = got
		}
	}

	if err := seedKanbans(db, p, nodeIDs, binTypeIDs); err != nil {
		return fmt.Errorf("seed kanbans: %w", err)
	}

	log.Printf("core: %d node types, %d payloads, %d nodes, %d bins, %d demands, %d kanbans",
		4, len(payloadIDs), len(nodeIDs), len(p.Bins), len(entries), len(p.Kanbans))
	return nil
}

// seedKanbans writes the config a kanban is through store.SaveKanban, the write
// the UI makes, so a seeded kanban and a hand-configured one are the same rows.
// The spec names supported processes; what lands is the core nodes their claims
// name, the resolution the settings modal makes at save time. Written every
// seed, like the lane gate point: a kanban is spec-owned, so an edited spec can
// change a level.
func seedKanbans(db *store.DB, p *plantspec.Plant, nodeIDs map[string]int64, binTypeIDs map[string]int64) error {
	// process name → the positions its claims name, in spec order: each claim's
	// node and the two paired with it. A press-index back position is where the
	// empty lands, and it is a supported position like the front (seedEdge gives
	// it a process node for the same reason).
	processNodes := map[string][]string{}
	styleProcess := map[string]string{}
	for _, s := range p.Styles {
		styleProcess[s.Name] = s.Process
	}
	for _, c := range p.Claims {
		proc, ok := styleProcess[c.Style]
		if !ok {
			continue
		}
		for _, node := range c.Positions() {
			if !slices.Contains(processNodes[proc], node) {
				processNodes[proc] = append(processNodes[proc], node)
			}
		}
	}

	for _, mg := range p.Kanbans {
		groupID, ok := nodeIDs[mg.Group]
		if !ok {
			return fmt.Errorf("kanban %q: zone not found among seeded nodes", mg.Group)
		}
		// zoneID is a named zone's node.
		zoneID := func(name string) (int64, error) {
			id, ok := nodeIDs[name]
			if !ok {
				return 0, fmt.Errorf("kanban %q: zone %q not found among seeded nodes", mg.Group, name)
			}
			return id, nil
		}
		change := store.KanbanChange{NodeID: groupID, EnsureRow: true, StationUID: &mg.Station, Strict: &mg.Strict}
		for _, l := range mg.Levels {
			btID, ok := binTypeIDs[l.BinType]
			if !ok {
				return fmt.Errorf("kanban %q: bin type %q not seeded", mg.Group, l.BinType)
			}
			want := l.Want
			change.Levels = append(change.Levels, store.KanbanLevelChange{BinTypeID: btID, Want: &want})
		}
		sources := make([]int64, 0, len(mg.Sources))
		for _, name := range mg.Sources {
			id, err := zoneID(name)
			if err != nil {
				return err
			}
			sources = append(sources, id)
		}
		change.Sources = &sources
		var supportIDs []int64
		for _, proc := range mg.Supports {
			for _, nodeName := range processNodes[proc] {
				id, ok := nodeIDs[nodeName]
				if !ok {
					continue
				}
				supportIDs = append(supportIDs, id)
			}
		}
		change.Supports = &supportIDs
		if len(mg.Pools) > 0 {
			change.Pools = map[int64]int{}
			for code, pool := range mg.Pools {
				family, err := db.EnsureCarrierFamily(code)
				if err != nil {
					return err
				}
				change.Pools[family] = pool
			}
		}
		if err := db.SaveKanban(change, "seeddev"); err != nil {
			return fmt.Errorf("kanban %q: %w", mg.Group, err)
		}
	}
	return nil
}

// seedBinLoaders derives the Core-owned bin_loaders aggregate from the plant's
// manual_swap claims. A claim is its own shared_window loader, a window_of
// claim a window, and home_of claims the positions of a dedicated_positions
// loader; allowed payloads become bin_loader_payloads with uop_threshold from
// the demand spec. Produce replenishes by threshold, consume by operator. A
// consume loader's auto_push and accept_partials come from loader_settings
// only. It goes through LoaderService's doors as the loaders page does
// (CreateLoader, SetPayload, SetHome), so each loader gets the group Core
// keeps for it (service/loader_group.go), and a spec the doors refuse fails
// the seed naming the loader. A (core_node, role) that exists is skipped.
func seedBinLoaders(db *store.DB, p *plantspec.Plant) error {
	svc := service.NewLoaderService(db, nil)
	settingsSeen := map[string]bool{}
	threshold := map[string]int{}
	for _, d := range p.Demands {
		if d.ReplenishUOPThreshold != nil {
			threshold[d.Node+"|"+d.Payload] = *d.ReplenishUOPThreshold
		}
	}
	type lkey struct{ node, role string }
	type pcfg struct {
		code   string
		thresh int
	}
	first := map[lkey]plantspec.Claim{}
	pls := map[lkey][]pcfg{}
	var order []lkey
	// windowsByLoader groups window nodes under their shared loader, which
	// presents one demand across them. window_of names an anchor node with its
	// own claim (the anchor is the loader) or a synthetic identity with none
	// (its windows are its only nodes, its config from their shared claim,
	// captured in windowLead and windowPls).
	windowsByLoader := map[string][]string{}
	windowLead := map[string]plantspec.Claim{} // window_of → first window claim (config source)
	windowPls := map[string][]pcfg{}           // window_of → deduped payload configs
	windowPlSeen := map[string]bool{}          // window_of|code, dedup across N windows
	// home_of groups dedicated positions (one payload each) under a
	// dedicated_positions loader; the same payload on two positions is legal.
	homesByLoader := map[string][]plantspec.Claim{} // home_of → dedicated position claims (ordered)
	homeLead := map[string]plantspec.Claim{}        // home_of → first home claim (config source)
	for _, c := range p.Claims {
		if !c.IsLoader() {
			continue
		}
		if c.WindowOf != "" {
			windowsByLoader[c.WindowOf] = append(windowsByLoader[c.WindowOf], c.CoreNode)
			if _, ok := windowLead[c.WindowOf]; !ok {
				windowLead[c.WindowOf] = c
			}
			codes := c.AllowedPayloads
			if len(codes) == 0 && c.Payload != "" {
				codes = []string{c.Payload}
			}
			for _, code := range codes {
				if windowPlSeen[c.WindowOf+"|"+code] {
					continue // windows share the loader's payload set — count it once
				}
				windowPlSeen[c.WindowOf+"|"+code] = true
				windowPls[c.WindowOf] = append(windowPls[c.WindowOf], pcfg{code, threshold[c.WindowOf+"|"+code]})
			}
			continue
		}
		if c.HomeOf != "" {
			homesByLoader[c.HomeOf] = append(homesByLoader[c.HomeOf], c)
			if _, ok := homeLead[c.HomeOf]; !ok {
				homeLead[c.HomeOf] = c
			}
			continue
		}
		k := lkey{c.CoreNode, c.Role}
		if _, ok := first[k]; !ok {
			first[k] = c
			order = append(order, k)
		}
		codes := c.AllowedPayloads
		if len(codes) == 0 && c.Payload != "" {
			codes = []string{c.Payload}
		}
		for _, code := range codes {
			pls[k] = append(pls[k], pcfg{code, threshold[c.CoreNode+"|"+code]})
		}
	}

	created := 0
	for _, k := range order {
		existing, err := db.GetLoaderByName(k.node, k.role)
		if err != nil {
			return fmt.Errorf("check loader %s/%s: %w", k.node, k.role, err)
		}
		settingsSeen[k.node] = true
		if existing != nil {
			continue
		}
		c := first[k]
		// Role-aware: produce → threshold (UOP threshold replenishment); consume → operator (drain).
		repl := "threshold"
		if k.role == "consume" {
			repl = "operator"
		}
		accept, err := loaderSettingsFor(p, k.node, k.role)
		if err != nil {
			return err
		}
		id, err := svc.CreateLoader(service.LoaderCreate{
			Name:          k.node,
			Role:          k.role,
			Layout:        "shared_window",
			Replenishment: repl,
			OutboundDest:  c.OutboundDestination,
			InboundSource: c.InboundSource,

			AcceptPartials: accept,
			AutoPush:       p.LoaderSettings[k.node].AutoPush,
		})
		if err != nil {
			return fmt.Errorf("create loader %s/%s: %w", k.node, k.role, err)
		}
		for _, pc := range pls[k] {
			if err := svc.SetPayload(id, pc.code, pc.thresh); err != nil {
				return fmt.Errorf("seed loader payload %s/%s: %w", k.node, pc.code, err)
			}
		}
		// Window homes: one per window_of child, or the anchor as the sole
		// window of a plain single-node loader, so every loader has at least
		// one member row. Windows carry no per-position payload (the shared
		// set rides bin_loader_payloads).
		wins := windowsByLoader[k.node]
		if len(wins) == 0 {
			wins = []string{k.node} // materialise the anchor as the sole window
		}
		for i, win := range wins {
			node, err := db.GetNodeByName(win)
			if err != nil || node == nil {
				return fmt.Errorf("seed loader %s window %s: node lookup: %w", k.node, win, err)
			}
			if err := svc.SetHome(id, node.ID, "", "", 0); err != nil {
				return fmt.Errorf("seed loader %s window home %s (#%d): %w", k.node, win, i, err)
			}
		}
		created++
	}

	// Synthetic-identity loaders: a window_of naming no anchor claim is a loader
	// with no node of its own, named by the label, its windows its only nodes
	// and its config from their shared claim. Nothing downstream needs a node:
	// the loader has no node column, the threshold monitor counts UOP per
	// payload, and empties deliver to the windows. Sorted for a stable seed.
	anchorNode := make(map[string]bool, len(order))
	for _, k := range order {
		anchorNode[k.node] = true
	}
	var synthIDs []string
	for id := range windowsByLoader {
		if !anchorNode[id] {
			synthIDs = append(synthIDs, id)
		}
	}
	sort.Strings(synthIDs)
	for _, id := range synthIDs {
		lead := windowLead[id]
		existing, err := db.GetLoaderByName(id, lead.Role)
		if err != nil {
			return fmt.Errorf("check synthetic loader %s/%s: %w", id, lead.Role, err)
		}
		settingsSeen[id] = true
		if existing != nil {
			continue
		}
		repl := "threshold"
		if lead.Role == "consume" {
			repl = "operator"
		}
		accept, err := loaderSettingsFor(p, id, lead.Role)
		if err != nil {
			return err
		}
		lid, err := svc.CreateLoader(service.LoaderCreate{
			Name:          id,
			Role:          lead.Role,
			Layout:        "shared_window",
			Replenishment: repl,
			OutboundDest:  lead.OutboundDestination,
			InboundSource: lead.InboundSource,

			AcceptPartials: accept,
			AutoPush:       p.LoaderSettings[id].AutoPush,
		})
		if err != nil {
			return fmt.Errorf("create synthetic loader %s/%s: %w", id, lead.Role, err)
		}
		for _, pc := range windowPls[id] {
			if err := svc.SetPayload(lid, pc.code, pc.thresh); err != nil {
				return fmt.Errorf("seed synthetic loader payload %s/%s: %w", id, pc.code, err)
			}
		}
		for i, win := range windowsByLoader[id] {
			node, err := db.GetNodeByName(win)
			if err != nil || node == nil {
				return fmt.Errorf("seed synthetic loader %s window %s: node lookup: %w", id, win, err)
			}
			if err := svc.SetHome(lid, node.ID, "", "", 0); err != nil {
				return fmt.Errorf("seed synthetic loader %s window home %s (#%d): %w", id, win, i, err)
			}
		}
		created++
	}

	// Dedicated-positions loaders (home_of): each home a single-payload
	// position, the identity the home_of label (never a node). The same
	// payload on two positions gives a demand_registry row each, and
	// loaders.DeliveryTargets routes to the named position. Sorted.
	var deckIDs []string
	for id := range homesByLoader {
		deckIDs = append(deckIDs, id)
	}
	sort.Strings(deckIDs)
	for _, id := range deckIDs {
		lead := homeLead[id]
		existing, err := db.GetLoaderByName(id, lead.Role)
		if err != nil {
			return fmt.Errorf("check dedicated loader %s/%s: %w", id, lead.Role, err)
		}
		settingsSeen[id] = true
		if existing != nil {
			continue
		}
		repl := "threshold"
		if lead.Role == "consume" {
			repl = "operator"
		}
		accept, err := loaderSettingsFor(p, id, lead.Role)
		if err != nil {
			return err
		}
		lid, err := svc.CreateLoader(service.LoaderCreate{
			Name:          id,
			Role:          lead.Role,
			Layout:        "dedicated_positions",
			Replenishment: repl,
			OutboundDest:  lead.OutboundDestination,
			InboundSource: lead.InboundSource,

			AcceptPartials: accept,
			AutoPush:       p.LoaderSettings[id].AutoPush,
		})
		if err != nil {
			return fmt.Errorf("create dedicated loader %s/%s: %w", id, lead.Role, err)
		}
		for i, hc := range homesByLoader[id] {
			node, err := db.GetNodeByName(hc.CoreNode)
			if err != nil || node == nil {
				return fmt.Errorf("seed dedicated loader %s position %s: node lookup: %w", id, hc.CoreNode, err)
			}
			code := hc.Payload
			if code == "" && len(hc.AllowedPayloads) > 0 {
				code = hc.AllowedPayloads[0]
			}
			thr := threshold[hc.CoreNode+"|"+code]
			if thr == 0 {
				thr = threshold[id+"|"+code] // loader-id-keyed demand fallback
			}
			// The kind too, not only the position: a buffer carries no
			// payload and no threshold, takes whatever comes back, and is
			// admitted to the source pool on kind alone; without it no spec
			// reaches dispatch placeForLoader's buffer arm.
			kind := protocol.LoaderHomeKindHome
			payload := code
			effThr := thr
			if hc.HomeKind == string(protocol.LoaderHomeKindBuffer) {
				kind = protocol.LoaderHomeKindBuffer
				payload = ""
				effThr = 0
			}
			if err := svc.SetHome(lid, node.ID, payload, kind, effThr); err != nil {
				return fmt.Errorf("seed dedicated loader %s position home %s (#%d): %w", id, hc.CoreNode, i, err)
			}
		}
		created++
	}

	// A loader_settings entry that named no loader would be silently inert.
	for name := range p.LoaderSettings {
		if !settingsSeen[name] {
			return fmt.Errorf("loader_settings %q names no loader the claims create", name)
		}
	}
	if created > 0 {
		log.Printf("core: seeded %d bin loader(s) into the aggregate", created)
	}
	return nil
}

// loaderSettingsFor resolves a loader's loader_settings entry through the
// admin door's own checks: accept_partials and auto_push are unloader-only.
// auto_push is read straight off the entry by the caller once this has passed.
func loaderSettingsFor(p *plantspec.Plant, name, role string) (bool, error) {
	ls := p.LoaderSettings[name]
	if ls.AcceptPartials && role != string(protocol.ClaimRoleConsume) {
		return false, fmt.Errorf("loader_settings %q: %w", name, service.ErrAcceptPartialsProduce)
	}
	if ls.AutoPush && role != string(protocol.ClaimRoleConsume) {
		return false, fmt.Errorf("loader_settings %q: %w", name, service.ErrAutoPushProduce)
	}
	return ls.AcceptPartials, nil
}

func ensureNodeType(db *store.DB, code, name string, synthetic bool) (int64, error) {
	if t, err := db.GetNodeTypeByCode(code); err == nil && t != nil {
		return t.ID, nil
	}
	nt := &nodes.NodeType{Code: code, Name: name, IsSynthetic: synthetic}
	if err := db.CreateNodeType(nt); err != nil {
		return 0, fmt.Errorf("create node type %s: %w", code, err)
	}
	return nt.ID, nil
}

func ensureNode(db *store.DB, name string, typeID, parentID *int64, zone string, depth *int, synthetic bool) (int64, error) {
	if n, err := db.GetNodeByName(name); err == nil && n != nil {
		return n.ID, nil
	}
	n := &nodes.Node{
		Name:        name,
		NodeTypeID:  typeID,
		ParentID:    parentID,
		Zone:        zone,
		Depth:       depth,
		IsSynthetic: synthetic,
		Enabled:     true,
	}
	if err := db.CreateNode(n); err != nil {
		return 0, fmt.Errorf("create node %s: %w", name, err)
	}
	return n.ID, nil
}

func ensureBinType(db *store.DB, code, requiredRobotGroup string, size plantspec.CarrierSize) (int64, error) {
	if bt, err := db.GetBinTypeByCode(code); err == nil && bt != nil {
		// Re-seed onto an existing plant, same reasoning as ensurePayload: the
		// yaml is the source of truth for the carrier restriction and its size,
		// and a plant seeded before the spec carried one would otherwise keep
		// dispatching its empties unrestricted while the spec says they are held
		// back.
		if bt.RequiredRobotGroup != requiredRobotGroup || bt.WidthIn != size.WidthIn ||
			bt.LengthIn != size.LengthIn || bt.HeightIn != size.HeightIn {
			bt.RequiredRobotGroup = requiredRobotGroup
			bt.WidthIn, bt.LengthIn, bt.HeightIn = size.WidthIn, size.LengthIn, size.HeightIn
			if err := db.UpdateBinType(bt); err != nil {
				return 0, fmt.Errorf("update bin type %s: %w", code, err)
			}
		}
		return bt.ID, nil
	}
	bt := &bins.BinType{Code: code, Description: code + " (dev)", RequiredRobotGroup: requiredRobotGroup,
		WidthIn: size.WidthIn, LengthIn: size.LengthIn, HeightIn: size.HeightIn}
	if err := db.CreateBinType(bt); err != nil {
		return 0, fmt.Errorf("create bin type %s: %w", code, err)
	}
	return bt.ID, nil
}

func ensurePayload(db *store.DB, pl plantspec.Payload) (int64, error) {
	if p, err := db.GetPayloadByCode(pl.Code); err == nil && p != nil {
		// Re-seed onto an existing plant: bring the robot group up to what the
		// spec now says. Without this, a plant seeded before the spec carried
		// robot groups keeps dispatching every part to the vendor default, and
		// the reason would be invisible — the yaml says one thing and the
		// database another.
		if p.RobotGroup != pl.RobotGroup ||
			p.NearEmptyEnabled != pl.NearEmptyEnabled ||
			p.NearEmptyRobotGroup != pl.NearEmptyRobotGroup ||
			p.NearEmptyThresholdPct != pl.NearEmptyThresholdPct {
			p.RobotGroup = pl.RobotGroup
			p.NearEmptyEnabled = pl.NearEmptyEnabled
			p.NearEmptyRobotGroup = pl.NearEmptyRobotGroup
			p.NearEmptyThresholdPct = pl.NearEmptyThresholdPct
			if err := db.UpdatePayload(p); err != nil {
				return 0, fmt.Errorf("update robot group on payload %s: %w", pl.Code, err)
			}
		}
		return p.ID, nil
	}
	p := &payloads.Payload{
		Code:        pl.Code,
		UOPCapacity: int(pl.UOPCapacity),
		Description: pl.Code + " (dev)",
		RobotGroup:  pl.RobotGroup,

		NearEmptyEnabled:      pl.NearEmptyEnabled,
		NearEmptyRobotGroup:   pl.NearEmptyRobotGroup,
		NearEmptyThresholdPct: pl.NearEmptyThresholdPct,
	}
	if err := db.CreatePayload(p); err != nil {
		return 0, fmt.Errorf("create payload %s: %w", pl.Code, err)
	}
	return p.ID, nil
}

// seedPartNumber is the part a seeded payload holds, deliberately not the
// payload code: a payload is a recipe, a part number a thing on a shelf, and
// code that confuses them still works when a fixture spells them the same.
// With the two different, a reader that looks up the wrong one resolves to
// nothing. The spec carries no part list, so one part per payload.
func seedPartNumber(payloadCode string) string { return payloadCode + "-P1" }

// ensurePayloadTemplate gives a seeded payload the manifest line that makes it
// countable.
//
// Both halves or neither: a bin manifest naming a part with no payload_manifest
// row behind it is a bin nothing can count, and every count derived from it —
// the inventory page's per-part rows, a CMS movement's quantity — comes out
// zero for a bin that is physically full.
func ensurePayloadTemplate(db *store.DB, payloadID int64, payloadCode string) error {
	items, err := db.ListPayloadManifest(payloadID)
	if err != nil {
		return fmt.Errorf("list payload manifest %s: %w", payloadCode, err)
	}
	if len(items) > 0 {
		return nil
	}
	// No cat id: the sim has no PLC declaring one, and inventing one would give
	// the wrong-part guard a value nobody supplied.
	if err := db.CreatePayloadManifestItem(&payloads.ManifestItem{
		PayloadID:     payloadID,
		PartNumber:    seedPartNumber(payloadCode),
		PartsPerCycle: 1,
	}, ""); err != nil {
		return fmt.Errorf("create payload manifest line for %s: %w", payloadCode, err)
	}
	return nil
}

// ensureBin returns (id, createdNow, err). createdNow=false means the bin
// already existed (re-run) and its manifest is left untouched.
func ensureBin(db *store.DB, label string, binTypeID, nodeID int64) (int64, bool, error) {
	if b, err := db.GetBinByLabel(label); err == nil && b != nil {
		return b.ID, false, nil
	}
	nid := nodeID
	b := &bins.Bin{BinTypeID: binTypeID, Label: label, NodeID: &nid, Status: "available"}
	if err := db.CreateBin(b); err != nil {
		return 0, false, fmt.Errorf("create bin %s: %w", label, err)
	}
	return b.ID, true, nil
}

// buildManifest renders a one-line manifest JSON for a loaded bin. It marshals
// domain.Manifest, so its tags are the ones the readers decode (catid). The
// argument is a part number, matched against payload_manifest.part_number by
// everything that counts a bin, and ensurePayloadTemplate seeds that line. No
// quantity: the count derives from uop_remaining (protocol.ManifestItem's count
// rule), which the caller's SetBinManifest writes.
// Scar: seeddev-manifest-names-the-part
func buildManifest(partNumber string) string {
	m := domain.Manifest{Items: []domain.ManifestEntry{{PartNumber: partNumber}}}
	b, err := json.Marshal(m)
	if err != nil {
		return `{"items":[]}`
	}
	return string(b)
}

func ptr(v int64) *int64 { return &v }
