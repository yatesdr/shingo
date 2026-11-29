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
			// ── THE MARK, AND THE REMOVAL TRAP ───────────────────────────
			//
			// Written unconditionally rather than only-when-absent: re-seeding an
			// edited spec has to be able to MOVE a mark, and a lane's gate point
			// is spec-owned state, not operator-owned state a seed should
			// preserve.
			//
			// AND IT HAS TO BE ABLE TO REMOVE ONE, which is what the `else`
			// branch is for and what this seeder could not do. A spec that MOVED
			// a mark took effect; a spec that DELETED one did not, because
			// SetNodeProperty was only ever reached with a non-empty value. So a
			// rig migrated from per-lane marks to group wait points came up still
			// lane-gated — the legacy key wins the resolution — and the whole
			// point of the migration run was to measure the group arm. The run
			// would be green, the numbers would be the OLD behaviour's, and
			// nothing would say so.
			//
			// Deleting rather than writing "" because the reader treats a blank
			// as absent either way, and a row that exists holding nothing is a
			// third state for the census to have an opinion about.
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
		// Flat positions: STOR children of the ZONE, with no lane between. This
		// is the shape a kanban has to be in — the save-time rules
		// refuse a group with lanes — so a spec that could not express it could
		// not stage one.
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
		// Bins must be 'available' for the retrieve resolver to
		// find them. Re-assert on every seed run (idempotent re-seed
		// may find existing bins with stale status from a prior run).
		if err := db.UpdateBinStatus(binID, domain.BinStatusAvailable); err != nil {
			return fmt.Errorf("bin %s set available: %w", b.Name, err)
		}
		if created && b.Payload != "" {
			manifest := buildManifest(seedPartNumber(b.Payload))
			if err := db.SetBinManifest(binID, manifest, b.Payload, int(b.UOP)); err != nil {
				return fmt.Errorf("bin %s set manifest: %w", b.Name, err)
			}
			// ConfirmBinManifest's 2nd arg is producedAt — it becomes the bin's
			// loaded_at, which FIFO retrieve orders by. Pass RFC3339 now so it
			// doesn't fall back to server time with a warning; AgeS backdates it so
			// a buried slot can be made the globally-oldest bin (reshuffle test).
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
	// Not a dedicated loader's position (home_of): its part is the pin on the
	// loader, and only the pin. The loader door refuses a position whose node
	// restricts its parts beside it (service checkPositionPayloads), and no
	// plant has one (2026-11-29), so the seed writes none.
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

	// --- bin-loader aggregate FIRST, then DERIVE demand_registry from it ---
	// BuildDemandRegistryFromAggregate is the Core-authored derivation production uses; it
	// stamps demand_registry.loader_id (the step-4 identity cutover) so the threshold
	// monitor mints LoaderKey and the Edge resolves a SYNTHETIC loader (e.g. multi-window
	// PLK_LOADER, whose anchor is not a node) by its token. The prior path wrote the
	// demands block straight to the registry, leaving loader_id NULL → the synthetic
	// loader's threshold signal dropped at the Edge (caught on the houseserver sim,
	// 2026-06-14). Thresholds still flow from the demands block: seedBinLoaders' threshold
	// map stamps them onto each loader's payload/home UOPThreshold, which the aggregate
	// derivation reads back. Must run AFTER the loaders exist.
	//
	// EVERY EDGE THE PLANT NAMES, not only its own: one plant file can run a
	// process on a second Edge (plantspec.Process.Edge), and that Edge registers
	// against this Core, so it is enrolled and given its registry here too.
	//
	// ENROLL THE STATION, NAMED. An Edge whose uid Core has no row for is
	// introduced unclaimed at its first register (registry.Introduce) and works
	// unnamed; enrolling here gives each dev station a claimed row and a name,
	// as a person naming it on Core's Stations page would. The name is the
	// Edge's place in Edges(): the plant's own is EDGE 1, the next EDGE 2.
	//
	// The uids are what the dev yamls carry (shingoedge.dev.yaml's station_uid
	// is the plant file's). They are opaque: nothing reads a part of one, and
	// a minted stn-… uid would do as well.
	//
	// Already-enrolled is the normal case on a re-seed and is not an error.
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

// seedKanbans writes the config a kanban is, through store.SaveKanban.
//
// THE SAME WRITE THE UI MAKES, not a seed-only shortcut, so a seeded kanban and a
// hand-configured one are the same rows — which is the only thing that makes the
// sim's staged shape evidence about the real one.
//
// SUPPORTS RESOLVE HERE. The spec names processes because that is what a person
// writes down; what lands in the table is the core nodes those processes' claims
// name, which is the same resolution the settings modal does at save time.
//
// Written unconditionally rather than only-when-absent: re-seeding an edited
// spec has to be able to CHANGE a level, and a kanban is spec-owned
// state, not operator-owned state a seed should preserve. Same rule the lane gate
// point follows.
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
// manual_swap claims — the dev-sim equivalent of the production migration, and
// what makes the Core-owned loader read path exercisable in the sim. A claim is
// its own shared_window loader, a window_of claim a window of one, and home_of
// claims the positions of a dedicated_positions loader; allowed payloads become
// bin_loader_payloads with uop_threshold from the demand spec. Replenishment:
// produce → threshold, consume → operator. A consume loader's auto_push and
// accept_partials come from the spec's loader_settings only; a loader claim's
// auto_push, auto_reorder and reorder_point are not read. Idempotent — skips a
// (core_node, role) that already exists.
//
// THROUGH THE LOADER SERVICE'S DOORS, as the loaders page writes them
// (CreateLoader, SetPayload, SetHome; brief M eighth answers, N10): so every
// seeded loader gets the group Core makes and keeps for it (service
// loader_group.go), its positions that stand in no group in it, and the sim
// runs the shape a plant gets once it saves its loaders. A spec the doors
// refuse fails the seed, naming the loader, rather than seeding what no plant
// could save.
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
	// windowsByLoader groups window nodes under their parent shared loader. A
	// claim with window_of set is NOT its own loader — its node becomes a window
	// home of the parent, so a shared loader presents one demand across N windows
	// (the multi-window model the grid editor authors in production). The window
	// node still got a Core node + Edge process_node from the normal seed path.
	//
	// window_of names EITHER an anchor node that has its own manual_swap claim (the
	// legacy anchor+windows shape — the anchor becomes the loader, windows hang off
	// it) OR a SYNTHETIC identity with no claim of its own (the clean shape — the
	// loader has no physical anchor node; its windows are its only nodes, and the
	// loader config is derived from the windows' shared claim below). windowLead /
	// windowPls capture that derived config so a synthetic loader can be built.
	windowsByLoader := map[string][]string{}
	windowLead := map[string]plantspec.Claim{} // window_of → first window claim (config source)
	windowPls := map[string][]pcfg{}           // window_of → deduped payload configs
	windowPlSeen := map[string]bool{}          // window_of|code, dedup across N windows
	// home_of groups dedicated POSITIONS (one payload each) under a dedicated_positions
	// loader — the dual of window_of's shared windows. Each home claim is its own
	// position; same payload on two positions is legal (the O2 lead-time-buffer case).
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
		// Window homes. A loader authored with explicit windows (window_of children)
		// gets one window per child. A plain single-node loader (no window_of) gets its
		// ANCHOR materialised as its sole window — step 1: every loader resolves to at
		// least one real member row, so the projectCoreLoader empty-windows fallback is
		// dead code (removed in 6b). Behaviour-preserving: the fallback already treated
		// such a loader's anchor as its window; this just makes it explicit data. Windows
		// carry no per-position payload (the shared set rides bin_loader_payloads).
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

	// Synthetic-identity loaders. A window_of that names no anchor claim is a loader
	// with NO physical anchor node: its identity is its surrogate id (minted onto the
	// wire as the loader_key token) and its name is the window_of label; its windows are
	// its only nodes (each a delivery target + its own operator HMI), and its config
	// comes from the windows' shared claim. This is the clean multi-window shape — no
	// phantom anchor node that never receives a bin. Nothing downstream needs the
	// identity to be a node: the loader carries no node column at all, the threshold
	// monitor accounts UOP system-wide per payload, and empties deliver to the windows.
	// Demand keys on the loader's first window node. Sorted for a deterministic seed.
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

	// Dedicated-positions loaders (home_of). Each home is a single-payload position;
	// the loader's identity is the home_of label (synthetic — never a node). Same
	// payload on two positions is legal and is the same-payload-two-position fixture
	// (each its own demand_registry row; the pooled threshold trips,
	// loaders.DeliveryTargets routes to the named position). Sorted for a deterministic seed.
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
			// KIND, not just position. This used to be omitted, so every seeded
			// position came out `home` (the column default) and no plant spec in
			// the repo could produce a buffer — which made placeForLoader's buffer
			// arm unreachable in the sim, and a busy home drain instead of falling
			// back. A buffer carries no payload and no threshold: it takes whatever
			// comes back, and InSourcePool() admits it on kind alone.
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

// seedPartNumber is the part a seeded payload holds.
//
// DELIBERATELY NOT THE PAYLOAD CODE. The two are different identifiers — a
// payload is a recipe, a part number is a thing on a shelf — and code that
// confuses them still works when a fixture spells them the same. Giving the
// sim a part number the payload code does not equal means a reader that looks
// up the wrong one resolves to nothing and says so, instead of quietly
// agreeing.
//
// The plant spec carries no part list, so one line per payload is the most a
// seed can honestly assert.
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

// buildManifest renders a one-line manifest JSON for a loaded bin.
//
// It marshals domain.Manifest rather than a local struct, and that is the
// point: the local struct it used to build wrote `part_number` and `quantity`,
// while domain.ManifestEntry reads `catid`. Every seeded bin therefore parsed
// to one item with an EMPTY CatID — which is not a decode error, so nothing
// said so. Anything keyed on the manifest's catid (the inventory listing's
// per-part rows, the CMS boundary totals) saw one nameless part across the
// whole sim plant. Building the domain type means the tags cannot drift again.
//
// THE ARGUMENT IS A PART NUMBER, NOT A PAYLOAD CODE. The line is matched
// against payload_manifest.part_number by everything that counts a bin, so
// seeding the code here made every sim bin resolve to a ratio of zero — the sim
// reproducing the release-path defect rather than being a place it would show up.
// ensurePayloadTemplate seeds the line this names.
//
// No quantity: the count is derived from uop_remaining (protocol.ManifestItem's
// count rule), and uop is written separately by the caller's SetBinManifest.
func buildManifest(partNumber string) string {
	m := domain.Manifest{Items: []domain.ManifestEntry{{PartNumber: partNumber}}}
	b, err := json.Marshal(m)
	if err != nil {
		return `{"items":[]}`
	}
	return string(b)
}

func ptr(v int64) *int64 { return &v }
