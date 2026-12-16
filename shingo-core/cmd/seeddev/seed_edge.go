package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"

	_ "modernc.org/sqlite" // pure-Go SQLite driver (CGO-free), same as shingo-edge

	"shingo/protocol"
	"shingocore/plantspec"
	"shingocore/store/nodes"
)

// sqlExec is the subset of *sql.DB and *sql.Tx that seedEdgeDB uses, so the
// same code runs inside a transaction (seedEdge) or directly against a DB
// (tests).
type sqlExec interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

// seedEdge writes the plant's Edge topology into the Edge's SQLite, which must
// exist and be migrated (the Edge boots before `make dev-seed`), by raw SQL:
// seeddev does not import the shingo-edge module, and no Edge seeding API is
// reachable from Core. The column lists track shingo-edge/store/schema; the
// tests' DDL is held to it by TestEdgeDDLMatchesTheEdgeBaseline. Inserts are
// INSERT OR IGNORE on each table's natural key, so a re-run is safe; a bound
// node's runtime row is replaced, and the Edge creates the rest (EnsureRuntime).
func seedEdge(dbPath string, p *plantspec.Plant, binIDByNode map[string]int64) error {
	// The edge process holds this SQLite open (WAL) and writes counter snapshots
	// on every poll; a long busy_timeout + seeding inside ONE transaction grabs
	// the single writer lock once instead of racing the edge per-INSERT (the
	// SQLITE_BUSY we hit otherwise).
	db, err := sql.Open("sqlite", dbPath+"?_busy_timeout=20000&_foreign_keys=on")
	if err != nil {
		return fmt.Errorf("open edge sqlite %s: %w", dbPath, err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		return fmt.Errorf("ping edge sqlite %s (is the edge migrated/running?): %w", dbPath, err)
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin edge tx: %w", err)
	}
	if err := seedEdgeDB(tx, p, binIDByNode); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// seedEdgeDB is split out so tests can pass a plain *sql.DB. binIDByNode
// (node name → core bin id, from seedCore) lets it bind each produce/consume
// node's runtime active_bin_id; an empty map (edge-only re-seed) skips that.
func seedEdgeDB(db sqlExec, p *plantspec.Plant, binIDByNode map[string]int64) error {
	// processes
	procIDs := make(map[string]int64)
	for _, pr := range p.Processes {
		id, err := edgeUpsert(db,
			`INSERT OR IGNORE INTO processes(name, description) VALUES(?, ?)`,
			`SELECT id FROM processes WHERE name=?`,
			[]any{pr.Name, pr.Name + " (dev)"}, []any{pr.Name})
		if err != nil {
			return fmt.Errorf("process %s: %w", pr.Name, err)
		}
		procIDs[pr.Name] = id
	}

	// styles (process_id + name unique)
	styleIDs := make(map[string]int64)
	styleProc := make(map[string]string)
	for _, s := range p.Styles {
		pid, ok := procIDs[s.Process]
		if !ok {
			return fmt.Errorf("style %s: process %q not seeded", s.Name, s.Process)
		}
		id, err := edgeUpsert(db,
			`INSERT OR IGNORE INTO styles(process_id, name, description, expected_catid) VALUES(?, ?, ?, ?)`,
			`SELECT id FROM styles WHERE process_id=? AND name=?`,
			[]any{pid, s.Name, s.Payload, s.ExpectedCATID}, []any{pid, s.Name})
		if err != nil {
			return fmt.Errorf("style %s: %w", s.Name, err)
		}
		styleIDs[s.Name] = id
		styleProc[s.Name] = s.Process
	}

	// Set each process's active style. Without active_style_id the Edge's claim
	// resolution (store.NodeClaimSet, requestedClaimAtNode) finds no claim and the
	// counter-delta tick handler skips every node — no
	// UOP tracking, no reorder/relief, no orders. This is the bootstrap key.
	activeStyleByProcess := make(map[string]string)
	for _, pr := range p.Processes {
		if pr.ActiveStyle == "" {
			continue
		}
		activeStyleByProcess[pr.Name] = pr.ActiveStyle
		sid, ok := styleIDs[pr.ActiveStyle]
		pid, pok := procIDs[pr.Name]
		if !ok || !pok {
			continue
		}
		if _, err := db.Exec(`UPDATE processes SET active_style_id=? WHERE id=?`, sid, pid); err != nil {
			return fmt.Errorf("set active_style for process %s: %w", pr.Name, err)
		}
	}

	// operator stations come from cell_configs (each ties a station to a process)
	stationIDs := make(map[string]int64)  // station code → id
	procStation := make(map[string]int64) // process name → operator station id
	for _, cc := range p.CellConfigs {
		pid, ok := procIDs[cc.Process]
		if !ok {
			continue
		}
		id, err := edgeUpsert(db,
			`INSERT OR IGNORE INTO operator_stations(process_id, code, name) VALUES(?, ?, ?)`,
			`SELECT id FROM operator_stations WHERE process_id=? AND code=?`,
			[]any{pid, cc.Station, cc.Station}, []any{pid, cc.Station})
		if err != nil {
			return fmt.Errorf("operator station %s: %w", cc.Station, err)
		}
		stationIDs[cc.Station] = id
		procStation[cc.Process] = id
	}

	// Per-window operator stations. A claim may pin its node to its OWN station
	// (operator_station) — the per-window-HMI model, one window per physical screen,
	// so an operator loads the bin in front of them with no window-picker. Create each
	// such station on the claim's process and map the node to it; the process_node
	// below uses this instead of the process default.
	claimStationByNode := make(map[string]int64) // core_node → operator station id
	for _, c := range p.Claims {
		if c.OperatorStation == "" {
			continue
		}
		pid, ok := procIDs[styleProc[c.Style]]
		if !ok {
			continue
		}
		id, err := edgeUpsert(db,
			`INSERT OR IGNORE INTO operator_stations(process_id, code, name) VALUES(?, ?, ?)`,
			`SELECT id FROM operator_stations WHERE process_id=? AND code=?`,
			[]any{pid, c.OperatorStation, c.OperatorStation}, []any{pid, c.OperatorStation})
		if err != nil {
			return fmt.Errorf("operator station %s (node %s): %w", c.OperatorStation, c.CoreNode, err)
		}
		stationIDs[c.OperatorStation] = id
		claimStationByNode[c.CoreNode] = id
	}

	// process_nodes: one per distinct (process, core_node) drawn from claims,
	// the claimed node and the position paired with it. A press-index back
	// slot has no claim of its own, but it is a position of the cell, as at a
	// plant: a recipe names it, and a preset may name only positions and
	// routing-set members. It takes the claim's station.
	pnIDByNode := make(map[string]int64) // core_node → process_node id (for runtime seeding)
	seenPN := make(map[string]bool)
	// A process with UnseededPairedNodes gets no row for a paired position no
	// claim names as its own node.
	unseeded := map[string]bool{}
	claimedNode := map[string]bool{}  // "process|core_node" a claim names as its own
	leftUnseeded := map[string]bool{} // "process|core_node" logged as left unmade
	for _, pr := range p.Processes {
		unseeded[pr.Name] = pr.UnseededPairedNodes
	}
	for _, c := range p.Claims {
		claimedNode[styleProc[c.Style]+"|"+c.CoreNode] = true
	}
	for _, c := range p.Claims {
		proc := styleProc[c.Style]
		pid, ok := procIDs[proc]
		if !ok {
			continue
		}
		opStation := sql.NullInt64{}
		if sid, ok := claimStationByNode[c.CoreNode]; ok {
			opStation = sql.NullInt64{Int64: sid, Valid: true} // per-window station
		} else if sid, ok := procStation[proc]; ok {
			opStation = sql.NullInt64{Int64: sid, Valid: true}
		}
		// One node at a time, by its field: the claimed node, then the
		// position paired with it.
		addNode := func(node string) error {
			key := proc + "|" + node
			if node == "" || seenPN[key] {
				return nil
			}
			seenPN[key] = true
			pnID, err := edgeUpsert(db,
				`INSERT OR IGNORE INTO process_nodes(process_id, operator_station_id, core_node_name, code, name) VALUES(?, ?, ?, ?, ?)`,
				`SELECT id FROM process_nodes WHERE process_id=? AND code=?`,
				[]any{pid, opStation, node, node, node}, []any{pid, node})
			if err != nil {
				return fmt.Errorf("process_node %s/%s: %w", proc, node, err)
			}
			pnIDByNode[node] = pnID
			return nil
		}
		if err := addNode(c.CoreNode); err != nil {
			return err
		}
		if unseeded[proc] && c.PairedCoreNode != "" && !claimedNode[proc+"|"+c.PairedCoreNode] {
			if key := proc + "|" + c.PairedCoreNode; !leftUnseeded[key] {
				leftUnseeded[key] = true
				log.Printf("edge: %s: no process_nodes row for paired position %s (unseeded_paired_nodes)", proc, c.PairedCoreNode)
			}
			continue
		}
		if err := addNode(c.PairedCoreNode); err != nil {
			return err
		}
	}

	// style_node_claims (the full claim row)
	claimIDByStyleNode := make(map[string]int64) // "style|core_node" → claim id
	for _, c := range p.Claims {
		// A loader gets no Edge claim row: Core owns loader configuration
		// (seedCore built the bin_loader from this entry), and the Edge
		// resolves the window through the aggregate and SynthClaim as at a
		// plant. The spec keeps swap_mode manual_swap: Claim.IsLoader reads it
		// (seedCore, simcalc, plantspec.Validate).
		if c.IsLoader() {
			continue
		}
		sid, ok := styleIDs[c.Style]
		if !ok {
			return fmt.Errorf("claim %s/%s: style %q not seeded", c.CoreNode, c.Style, c.Style)
		}
		// The raw INSERT bypasses the Edge's UpsertClaim allowlist, so the same
		// swap_mode gate is mirrored here (blank, retired "simple" and typos
		// refused). The Edge's keep_staged_node spot check
		// (processes.CheckKeepStagedSpots) is a whole-table rule;
		// plantspec.Validate, which main runs first, carries its twin.
		if !slices.Contains(protocol.ConfigurableSwapModes(), protocol.SwapMode(c.SwapMode)) {
			return fmt.Errorf("claim %s/%s: swap_mode %q is not configurable (simple is retired; use a real mode)", c.CoreNode, c.Style, c.SwapMode)
		}
		if _, err := db.Exec(`
			INSERT OR IGNORE INTO style_node_claims
			  (style_id, core_node_name, role, swap_mode, payload_code,
			   reorder_point, auto_reorder, inbound_staging, outbound_staging,
			   inbound_source, outbound_destination, allowed_payload_codes,
			   paired_core_node, refill_by,
			   changeover_evac_nodes,
			   changeover_carryover_disposition,
			   key_route, key_task,
			   auto_push, auto_confirm, keep_staged_node, partial_destination)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			sid, c.CoreNode, c.Role, c.SwapMode, c.Payload,
			c.ReorderPoint, b2i(c.AutoReorder), c.InboundStaging, c.OutboundStaging,
			c.InboundSource, c.OutboundDestination, jsonList(c.AllowedPayloads),
			c.PairedCoreNode, string(c.RefillBy.OrDefault()),
			jsonList(c.ChangeoverEvacNodes),
			carryoverOrReplace(c.ChangeoverCarryoverDisposition),
			jsonList(c.KeyRoute), c.KeyTask,
			b2i(c.AutoPush), b2i(c.AutoConfirm), c.KeepStagedNode, c.PartialDestination); err != nil {
			return fmt.Errorf("claim %s/%s: %w", c.CoreNode, c.Style, err)
		}
		var claimID int64
		if err := db.QueryRow(`SELECT id FROM style_node_claims WHERE style_id=? AND core_node_name=?`, sid, c.CoreNode).Scan(&claimID); err != nil {
			return fmt.Errorf("claim %s/%s id: %w", c.CoreNode, c.Style, err)
		}
		claimIDByStyleNode[c.Style+"|"+c.CoreNode] = claimID
	}

	// The routing set and the part set, as an engineer writes them: every name
	// a process's claims route through, in its role, origin 'engineer',
	// enabled, in first-named order, less the process's own positions (those
	// are process_nodes). The part set is every payload the claims name plus
	// plantspec.Process.Parts. PIN: TestSeedEdge_WritesRoutingAndPartSets
	routingRows, routingParts := 0, 0
	routingSeq := map[string]int{}
	seenRouting := map[string]bool{}
	seenPart := map[string]bool{}
	addRouting := func(proc, name, role string) error {
		name = strings.TrimSpace(name)
		key := proc + "|" + role + "|" + name
		if name == "" || seenPN[proc+"|"+name] || seenRouting[key] {
			return nil
		}
		seenRouting[key] = true
		seq := routingSeq[proc+"|"+role]
		routingSeq[proc+"|"+role]++
		if _, err := db.Exec(`INSERT OR IGNORE INTO process_routing_nodes
			(process_id, core_node_name, role, sequence, enabled, origin, called_by)
			VALUES (?, ?, ?, ?, 1, 'engineer', 'seeddev')`, procIDs[proc], name, role, seq); err != nil {
			return fmt.Errorf("routing node %s/%s (%s): %w", proc, name, role, err)
		}
		routingRows++
		return nil
	}
	addPart := func(proc, code string) error {
		if code == "" || seenPart[proc+"|"+code] {
			return nil
		}
		seenPart[proc+"|"+code] = true
		if _, err := db.Exec(`INSERT OR IGNORE INTO process_payloads(process_id, payload_code) VALUES(?, ?)`,
			procIDs[proc], code); err != nil {
			return fmt.Errorf("part set %s/%s: %w", proc, code, err)
		}
		routingParts++
		return nil
	}
	for _, c := range p.Claims {
		proc := styleProc[c.Style]
		if _, ok := procIDs[proc]; !ok || c.IsLoader() {
			continue
		}
		for _, leg := range []struct{ name, role string }{
			{c.InboundSource, "source"},
			{c.OutboundDestination, "destination"},
			{c.InboundStaging, "staging"},
			{c.OutboundStaging, "staging"},
		} {
			if err := addRouting(proc, leg.name, leg.role); err != nil {
				return err
			}
		}
		if err := addPart(proc, c.Payload); err != nil {
			return err
		}
	}
	for _, pr := range p.Processes {
		for _, code := range pr.Parts {
			if err := addPart(pr.Name, code); err != nil {
				return err
			}
		}
	}

	// Reporting points (style_id + plc/tag), and the counter the owning
	// process declares: the poller reads reporting_points, the rest of the
	// engine the process's counter columns (binDrainedAtCoreNode gates on
	// them), so both are written. A point names a style, a style its process.
	// PIN: TestSeedEdge_ProcessDeclaresItsCounter
	type procCounter struct{ plc, tag, style string }
	counterByProc := map[string]procCounter{}
	var counterProcOrder []string
	for _, rp := range p.ReportingPoints {
		var sid int64
		if rp.Style != "" {
			id, ok := styleIDs[rp.Style]
			if !ok {
				return fmt.Errorf("reporting point %s/%s: style %q not seeded", rp.PLCName, rp.TagName, rp.Style)
			}
			sid = id
		}
		if _, err := db.Exec(
			`INSERT OR IGNORE INTO reporting_points(style_id, plc_name, tag_name, enabled) VALUES(?,?,?,1)`,
			sid, rp.PLCName, rp.TagName); err != nil {
			return fmt.Errorf("reporting point %s/%s: %w", rp.PLCName, rp.TagName, err)
		}

		proc := styleProc[rp.Style]
		if proc == "" {
			// A styleless point names no process, so there is nothing to declare
			// it on. The poll reads only a point on its process's counter tag, so
			// it never polls; the Edge logs it at boot as a point it skips.
			continue
		}
		// ONE PROCESS, ONE COUNTER. The three columns hold exactly one, so two
		// different ones is a plant this seeder cannot honour — and picking
		// either would make the process declare a counter it does not have.
		// Refuse by name so the yaml line is findable. Two points naming the
		// SAME counter (the -RUN/-ALT pair) is not a conflict and is normal.
		if prev, ok := counterByProc[proc]; ok {
			if prev.plc != rp.PLCName || prev.tag != rp.TagName {
				return fmt.Errorf("process %s is given two different counters by its reporting points: "+
					"%s/%s (style %s) and %s/%s (style %s) — a process declares exactly one",
					proc, prev.plc, prev.tag, prev.style, rp.PLCName, rp.TagName, rp.Style)
			}
			continue
		}
		counterByProc[proc] = procCounter{plc: rp.PLCName, tag: rp.TagName, style: rp.Style}
		counterProcOrder = append(counterProcOrder, proc)
	}
	// Spec order, not map order, so a failing seed fails the same way twice.
	for _, proc := range counterProcOrder {
		pid, ok := procIDs[proc]
		if !ok {
			continue
		}
		cn := counterByProc[proc]
		if _, err := db.Exec(
			`UPDATE processes SET counter_plc_name=?, counter_tag_name=?, counter_enabled=1 WHERE id=?`,
			cn.plc, cn.tag, pid); err != nil {
			return fmt.Errorf("process %s counter %s/%s: %w", proc, cn.plc, cn.tag, err)
		}
	}
	// STATION COUNTERS read the process's own counter PLC, so a process with
	// no production counter has none to read and is refused by name. The row
	// is written unread (it seeds at its first poll); its positions are bound.
	for _, sc := range p.StationCounters {
		cn, ok := counterByProc[sc.Process]
		pid, pok := procIDs[sc.Process]
		if !ok || !pok {
			return fmt.Errorf("station counter %s: process %s declares no production counter to read it beside", sc.TagName, sc.Process)
		}
		if _, err := db.Exec(`INSERT OR IGNORE INTO line_counters(process_id, label, plc_name, tag_name) VALUES(?,?,?,?)`,
			pid, sc.Label, cn.plc, sc.TagName); err != nil {
			return fmt.Errorf("station counter %s: %w", sc.TagName, err)
		}
		for _, n := range sc.Nodes {
			if _, err := db.Exec(`UPDATE process_nodes SET line_counter_id =
				(SELECT id FROM line_counters WHERE plc_name = ? AND tag_name = ?)
				WHERE process_id = ? AND core_node_name = ?`, cn.plc, sc.TagName, pid, n); err != nil {
				return fmt.Errorf("station counter %s: bind %s: %w", sc.TagName, n, err)
			}
		}
	}

	// payload_catalog (edge mirror of core payloads). id is explicit; we assign
	// sequential ids in spec order — on a fresh core DB these match core's serial
	// payload ids (created in the same order). Code is the authoritative key.
	for i, pl := range p.Payloads {
		if _, err := db.Exec(
			`INSERT OR REPLACE INTO payload_catalog(id, name, code, uop_capacity) VALUES(?,?,?,?)`,
			int64(i+1), pl.Code, pl.Code, pl.UOPCapacity); err != nil {
			return fmt.Errorf("payload_catalog %s: %w", pl.Code, err)
		}
	}

	// Runtime states bind each produce/consume cell node's active bin (its
	// active-style claim's), or the loops never bootstrap; loaders are left to
	// EnsureRuntime, the parked A/B side gets active_pull=0, and INSERT OR
	// REPLACE resets a re-seed. A named cart's part is known (source "seed"); a
	// consume seat's payloadless bin seeds as an unannounced cart, part assumed.
	binUOPByNode := make(map[string]int64)
	binPartByNode := make(map[string]string)
	for _, b := range p.Bins {
		binUOPByNode[b.Slot] = b.UOP
		binPartByNode[b.Slot] = b.Payload
	}
	runtimeSeeded := 0
	for _, c := range p.Claims {
		if c.IsLoader() || (c.Role != "produce" && c.Role != "consume") {
			continue
		}
		if activeStyleByProcess[styleProc[c.Style]] != c.Style {
			continue // only the node's active-style claim binds the runtime
		}
		binID, hasBin := binIDByNode[c.CoreNode]
		pnID, hasPN := pnIDByNode[c.CoreNode]
		claimID, hasClaim := claimIDByStyleNode[c.Style+"|"+c.CoreNode]
		if !hasBin || !hasPN || !hasClaim {
			continue
		}
		part := binPartByNode[c.CoreNode]
		known, source := 0, ""
		switch {
		case part != "":
			known, source = 1, "seed"
		case c.Role == "consume" && c.Payload != "":
			part, source = c.Payload, "assumed"
		}
		if _, err := db.Exec(
			`INSERT OR REPLACE INTO process_node_runtime_states
			  (process_node_id, active_claim_id, active_bin_id, active_bin_epoch, remaining_uop_cached, active_pull,
			   lineside_payload_code, lineside_payload_known, lineside_source, lineside_at)
			  VALUES (?,?,?,1,?,?,?,?,?, CASE WHEN ? != '' THEN datetime('now') ELSE '' END)`,
			pnID, claimID, binID, binUOPByNode[c.CoreNode], b2i(c.IsActivePull()),
			part, known, source, source); err != nil {
			return fmt.Errorf("runtime state for %s: %w", c.CoreNode, err)
		}
		runtimeSeeded++
	}

	log.Printf("edge: %d processes, %d styles, %d operator stations, %d claims, %d routing rows, %d part-set rows, %d reporting points, %d catalog payloads, %d runtime states",
		len(procIDs), len(styleIDs), len(stationIDs), len(p.Claims), routingRows, routingParts, len(p.ReportingPoints), len(p.Payloads), runtimeSeeded)
	return nil
}

// jsonList encodes a string list the way the Edge store reads it back: a JSON
// array, and the empty string for an empty list rather than "[]". The read is
// json.Unmarshal with its error discarded, so another format decodes to no
// list without a word; the three list columns share this one encoder.
// PIN: TestSeedEdge_ClaimConfigRoundTrips
func jsonList(items []string) string {
	if len(items) == 0 {
		return ""
	}
	data, err := json.Marshal(items)
	if err != nil {
		return ""
	}
	return string(data)
}

// edgeUpsert runs an INSERT-OR-IGNORE then selects the natural-key row's id.
func edgeUpsert(db sqlExec, insertSQL, selectSQL string, insertArgs, selectArgs []any) (int64, error) {
	if _, err := db.Exec(insertSQL, insertArgs...); err != nil {
		return 0, err
	}
	var id int64
	if err := db.QueryRow(selectSQL, selectArgs...).Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// crossValidate confirms every edge node reference resolves to a core node: the
// process_nodes' core_node_name and each claim's inbound_source /
// outbound_destination. The spec validator already enforces internal
// consistency, so this catches a *seeding* bug (a node that didn't get created)
// rather than a spec error. Reports all mismatches at once.
func crossValidate(coreDB coreNodeChecker, edgeDBPath string) error {
	db, err := sql.Open("sqlite", edgeDBPath+"?_busy_timeout=5000")
	if err != nil {
		return fmt.Errorf("open edge sqlite: %w", err)
	}
	defer db.Close()

	var problems []string
	resolves := func(name string) bool {
		if name == "" {
			return true
		}
		n, err := coreDB.GetNodeByName(name)
		return err == nil && n != nil
	}

	pnRows, err := db.Query(`SELECT DISTINCT core_node_name FROM process_nodes WHERE core_node_name != ''`)
	if err != nil {
		return fmt.Errorf("query process_nodes: %w", err)
	}
	for pnRows.Next() {
		var name string
		if err := pnRows.Scan(&name); err != nil {
			pnRows.Close()
			return err
		}
		if !resolves(name) {
			problems = append(problems, fmt.Sprintf("edge process_node core_node_name %q has no matching core node", name))
		}
	}
	pnRows.Close()

	clRows, err := db.Query(`SELECT core_node_name, inbound_source, outbound_destination FROM style_node_claims`)
	if err != nil {
		return fmt.Errorf("query style_node_claims: %w", err)
	}
	for clRows.Next() {
		var node, inSrc, outDst string
		if err := clRows.Scan(&node, &inSrc, &outDst); err != nil {
			clRows.Close()
			return err
		}
		if !resolves(inSrc) {
			problems = append(problems, fmt.Sprintf("claim %s inbound_source %q has no matching core node", node, inSrc))
		}
		if !resolves(outDst) {
			problems = append(problems, fmt.Sprintf("claim %s outbound_destination %q has no matching core node", node, outDst))
		}
	}
	clRows.Close()

	if len(problems) > 0 {
		return fmt.Errorf("%d cross-DB mismatch(es):\n  - %s", len(problems), strings.Join(problems, "\n  - "))
	}
	return nil
}

// coreNodeChecker is the slice of *store.DB crossValidate needs (also lets tests
// pass a fake).
type coreNodeChecker interface {
	GetNodeByName(name string) (*nodes.Node, error)
}

// carryoverOrReplace writes the column's default when the plant file says
// nothing, so a seeded row and a UI-created row agree. An empty string in this
// column would read as unset to anything checking it literally.
func carryoverOrReplace(d string) string {
	if d == "" {
		return "replace"
	}
	return d
}
