package sourceability

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"shingocore/store/internal/helpers"
	"shingocore/store/plantclaims"
	"shingocore/store/stationlog"
)

// BuildInputs assembles the plant snapshot Compute consumes, in plain reads:
// the mirrored styles and claims, the available pool per payload, the
// in-process pool, the current line UOP per node and the rates over
// rateWindow. It does not read ActiveStyles: the debounced recompute calls it
// too and only the full pass's samples need that map, so the full pass reads
// it itself, and a failure there costs the samples, not the verdict.
// PIN: TestBudget_RecomputeKeys
func BuildInputs(db *sql.DB, rateWindow time.Duration) (Inputs, error) {
	styles, claims, err := loadStylesAndClaims(db)
	if err != nil {
		return Inputs{}, err
	}
	pool, undeclared, present, err := availablePoolByPayload(db)
	if err != nil {
		return Inputs{}, err
	}
	onLine, err := onLinePoolByProcess(db)
	if err != nil {
		return Inputs{}, err
	}
	lineUOP, err := lineUOPByNode(db)
	if err != nil {
		return Inputs{}, err
	}
	rates, err := consumptionRates(db, rateWindow)
	if err != nil {
		return Inputs{}, err
	}
	return Inputs{Styles: styles, Claims: claims, Pool: pool, UndeclaredCarrier: undeclared, Present: present,
		OnLine: onLine, LineUOP: lineUOP, RatePerSec: rates.consume, RatePerNode: rates.consumeByNode,
		ProduceRatePerSec: rates.produce, ProduceRatePerNode: rates.produceByNode}, nil
}

// loadStylesAndClaims reads the whole plant.claims mirror: every configured
// (process, style) plus its sourceability claims. A style with no claims still
// appears, so an all-styles recompute reports it (not_configured).
func loadStylesAndClaims(db *sql.DB) ([]plantclaims.ProcessKey, map[plantclaims.ProcessKey][]plantclaims.ClaimRow, error) {
	styleRows, err := db.Query(`SELECT process_id, style_id FROM process_styles ORDER BY process_id, style_id`)
	if err != nil {
		return nil, nil, fmt.Errorf("sourceability: load styles: %w", err)
	}
	defer styleRows.Close()
	var styles []plantclaims.ProcessKey
	for styleRows.Next() {
		var k plantclaims.ProcessKey
		if err := styleRows.Scan(&k.ProcessID, &k.StyleID); err != nil {
			return nil, nil, fmt.Errorf("sourceability: scan style: %w", err)
		}
		styles = append(styles, k)
	}
	if err := styleRows.Err(); err != nil {
		return nil, nil, fmt.Errorf("sourceability: styles rows: %w", err)
	}

	claimRows, err := db.Query(
		`SELECT process_id, style_id, core_node_name, payload_code, allowed_payload_codes, seq, reorder_point,
		        role, swap_mode, inbound_source, uop_capacity
		 FROM style_claims`)
	if err != nil {
		return nil, nil, fmt.Errorf("sourceability: load claims: %w", err)
	}
	defer claimRows.Close()
	claims := make(map[plantclaims.ProcessKey][]plantclaims.ClaimRow)
	for claimRows.Next() {
		var (
			c           plantclaims.ClaimRow
			allowedJSON string
		)
		// role, swap_mode, inbound_source and uop_capacity are the forecaster's:
		// which claims are places, their level (ClaimRow.DemandLevel) and where
		// their supply comes from. More columns on the statement both paths
		// share, no statement more.
		if err := claimRows.Scan(&c.ProcessID, &c.StyleID, &c.CoreNodeName, &c.PayloadCode, &allowedJSON, &c.Seq, &c.ReorderPoint,
			&c.Role, &c.SwapMode, &c.InboundSource, &c.UOPCapacity); err != nil {
			return nil, nil, fmt.Errorf("sourceability: scan claim: %w", err)
		}
		if allowedJSON != "" {
			_ = json.Unmarshal([]byte(allowedJSON), &c.AllowedPayloadCodes)
		}
		k := plantclaims.ProcessKey{ProcessID: c.ProcessID, StyleID: c.StyleID}
		claims[k] = append(claims[k], c)
	}
	if err := claimRows.Err(); err != nil {
		return nil, nil, fmt.Errorf("sourceability: claims rows: %w", err)
	}
	return styles, claims, nil
}

// availablePoolByPayload counts, per payload, over the same rows in one
// statement (it runs on every recompute): the bins dispatch could source now
// (helpers.BinSourceableSQL, the predicate FindSourceFIFO asks); the bins in a
// carrier their payload does not declare (the stamp every finding surface
// reads, helpers.BinInUndeclaredCarrierSQL), stock the pool refuses, so the
// verdict can say "fix the carrier" rather than "make more"; and the bins
// present as stock at all (helpers.BinPresentSQL), whose zero is Absent. The
// nodes join is LEFT for the findings, as a flagged carrier at no node is
// still one; it moves neither other count, whose predicates need an enabled
// node. A pure count: it holds nothing.
// PIN: TestBuildInputs_CarriesTheCarrierRuleFindingBesideThePool
func availablePoolByPayload(db *sql.DB) (pool, undeclared, present map[string]int, err error) {
	rows, err := db.Query(`
		SELECT b.payload_code,
		       COUNT(*) FILTER (WHERE ` + helpers.BinSourceableSQL("b.payload_code") + `),
		       COUNT(*) FILTER (WHERE ` + helpers.BinInUndeclaredCarrierSQL + `),
		       COUNT(*) FILTER (WHERE ` + helpers.BinPresentSQL + `)
		FROM bins b
		LEFT JOIN nodes n ON n.id = b.node_id
		WHERE b.payload_code <> ''
		GROUP BY b.payload_code`)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("sourceability: available pool: %w", err)
	}
	defer rows.Close()
	pool = make(map[string]int)
	undeclared = make(map[string]int)
	present = make(map[string]int)
	for rows.Next() {
		var (
			payload          string
			n, flagged, here int
		)
		if err := rows.Scan(&payload, &n, &flagged, &here); err != nil {
			return nil, nil, nil, fmt.Errorf("sourceability: scan pool: %w", err)
		}
		pool[payload] = n
		present[payload] = here
		// Absent, not zero: a payload with no findings must not seed the map,
		// because Compute uses presence to decide whether the sentence has a
		// second half at all.
		if flagged > 0 {
			undeclared[payload] = flagged
		}
	}
	return pool, undeclared, present, rows.Err()
}

// onLinePoolByProcess counts, process to payload, the bins already inside a
// process carrying what it needs that dispatch cannot fetch: status 'staged',
// unheld, manifest confirmed, at a live node. A bin at the line satisfies a
// claim with no robot, and lineUOPByNode already counts its UOP. The scope is
// the process, not the node (a cell is one process spanning several nodes),
// from style_claims' core_node_name; COUNT(DISTINCT b.id) because the join
// repeats a node per claim. Disjoint from Pool, which excludes 'staged'.
// PIN: TestCompute_StagedStockInSameProcessSatisfies
// PIN: TestCompute_StagedStockInAnotherProcessDoesNotSatisfy
func onLinePoolByProcess(db *sql.DB) (map[string]map[string]int, error) {
	rows, err := db.Query(`
		SELECT sc.process_id, b.payload_code, COUNT(DISTINCT b.id)
		FROM bins b
		JOIN nodes n ON n.id = b.node_id
		JOIN style_claims sc ON sc.core_node_name = n.name
		WHERE b.payload_code <> ''
		  AND ` + helpers.BinAtLiveNodeSQL + `
		  AND ` + helpers.BinUnheldSQL + `
		  AND b.manifest_confirmed = true
		  AND b.status = 'staged'
		GROUP BY sc.process_id, b.payload_code`)
	if err != nil {
		return nil, fmt.Errorf("sourceability: on-line pool: %w", err)
	}
	defer rows.Close()
	out := make(map[string]map[string]int)
	for rows.Next() {
		var (
			process string
			payload string
			n       int
		)
		if err := rows.Scan(&process, &payload, &n); err != nil {
			return nil, fmt.Errorf("sourceability: scan on-line pool: %w", err)
		}
		if out[process] == nil {
			out[process] = make(map[string]int)
		}
		out[process][payload] = n
	}
	return out, rows.Err()
}

// lineUOPByNode returns the UOP present at each node (a line's time-to-empty
// numerator), keyed by node name; bins with no stock are left out, and a node
// with nothing staged is absent. A disabled node contributes nothing
// (helpers.NodeEnabledSQL): stock at one would make a line look supplied by
// material no automation will fetch, and the replenishment it needs would not
// be raised.
func lineUOPByNode(db *sql.DB) (map[string]int, error) {
	rows, err := db.Query(`
		SELECT n.name, COALESCE(SUM(b.uop_remaining), 0)
		FROM bins b
		JOIN nodes n ON n.id = b.node_id
		WHERE ` + helpers.StockSQL("b") + `
		  AND ` + helpers.NodeEnabledSQL + `
		GROUP BY n.name`)
	if err != nil {
		return nil, fmt.Errorf("sourceability: line uop: %w", err)
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var (
			node string
			uop  int
		)
		if err := rows.Scan(&node, &uop); err != nil {
			return nil, fmt.Errorf("sourceability: scan line uop: %w", err)
		}
		out[node] = uop
	}
	return out, rows.Err()
}

// nodePayload is the per-node rate key: one cell's (node, payload) pair. A
// struct key rather than a concatenated string so a reader can never parse it
// back wrong.
type nodePayload struct {
	Node    string
	Payload string
}

// consumptionRates derives velocities (UOP/sec) at two grains in one scan:
// per payload plant-wide, and per (node name, payload), the claim's own
// spelling, for one cell's line TTE. Consumption is a stroke that took parts
// off a cart (stationlog.DrawsSQL, before a station's log and on it), by reason:
//
//   - consume_tick: ordinary consumption at the bin.
//   - ab_fallthrough: real consumption stamped on the inactive node of an A/B
//     pair (the old stream's wire carries no node; node_id is the bin's at
//     apply time), so it counts plant-wide and not per node: an under-count on
//     the active node beats a wrong node. A log's draw names its seat and is
//     a consume_tick there.
//   - operator_correction and capture_reduction are not consumption.
//
// lineside_drain_ledger is a second consumption source (a drain is
// consumption at a node from a pile, not a bin event; every row is a drain),
// and produce_tick rows fill production rates of their own that do not fold
// into consumption. A NULL node folds into the payload grain only.
// PIN: TestRate_ABFallthroughCountsPlantWideOnly
// PIN: TestRate_DrainsFoldIntoBothGrains
// PIN: TestRate_TheDayAfterAnInPlaceUpgradeAnswersAsTheDayBefore
// PIN: TestDraws_TheReadersReadTheSameBeforeAndAfterTheFlip
func consumptionRates(db *sql.DB, window time.Duration) (ledgerRates, error) {
	r := ledgerRates{consume: map[string]float64{}, consumeByNode: map[nodePayload]float64{},
		produce: map[string]float64{}, produceByNode: map[nodePayload]float64{}}
	secs := window.Seconds()
	if secs <= 0 {
		return r, nil
	}
	// Three arms in one statement: the strokes' ticks and fallthrough, produce
	// ticks, and lineside drains, keyed on the pile's node and so never NULL.
	// Each sums its own units (UOP or qty), and the UNION keeps the Go fold
	// below one spelling.
	rows, err := db.Query(`
		WITH draws AS (
			SELECT d.payload_code, COALESCE(n.name, '') AS node_name, d.reason, d.parts
			FROM (`+stationlog.DrawsSQL()+`) d
			LEFT JOIN nodes n ON n.id = d.node_id
			WHERE d.applied_at >= NOW() - make_interval(secs => $1))
		SELECT payload_code, node_name, reason, consumed FROM (
			SELECT payload_code, node_name, reason, COALESCE(SUM(-parts), 0) AS consumed
			FROM draws
			WHERE reason IN ('consume_tick','ab_fallthrough') AND parts < 0 AND payload_code <> ''
			GROUP BY payload_code, node_name, reason
			UNION ALL
			SELECT payload_code, node_name, reason, COALESCE(SUM(parts), 0)
			FROM draws
			WHERE reason = 'produce_tick' AND parts > 0 AND payload_code <> ''
			GROUP BY payload_code, node_name, reason
			UNION ALL
			SELECT d.payload_code, n.name, 'consume_drain',
			       COALESCE(SUM(d.before_qty - d.after_qty), 0)
			FROM lineside_drain_ledger d
			JOIN nodes n ON n.id = d.node_id
			WHERE d.after_qty < d.before_qty
			  AND d.payload_code <> ''
			  AND d.applied_at >= NOW() - make_interval(secs => $1)
			GROUP BY d.payload_code, n.name
		) u`, secs)
	if err != nil {
		return r, fmt.Errorf("sourceability: consumption rates: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			payload, node, reason string
			consumed              int64
		)
		if err := rows.Scan(&payload, &node, &reason, &consumed); err != nil {
			return r, fmt.Errorf("sourceability: scan rates: %w", err)
		}
		if consumed <= 0 {
			continue
		}
		if reason == "produce_tick" {
			r.produce[payload] += float64(consumed) / secs
			if node != "" {
				r.produceByNode[nodePayload{Node: node, Payload: payload}] += float64(consumed) / secs
			}
			continue
		}
		r.consume[payload] += float64(consumed) / secs
		// The A/B rule above: fallthrough rows sum plant-wide, never per-node.
		// Drain rows (node never NULL from their arm) fold per-node always.
		if node != "" && reason != "ab_fallthrough" {
			r.consumeByNode[nodePayload{Node: node, Payload: payload}] += float64(consumed) / secs
		}
	}
	return r, rows.Err()
}

// ledgerRates is consumptionRates' four maps: consumption and production, each
// plant-wide per payload and per (node, payload), UOP per second.
type ledgerRates struct {
	consume, produce             map[string]float64
	consumeByNode, produceByNode map[nodePayload]float64
}

// NodeRates is consumptionRates' node grain, for a reader that wants a line's
// own rate and nothing plant-wide: the /inventory Lines table's time left. The
// same one statement, so the page and the sourcing verdict cannot read two
// different rates for one line.
type NodeRates struct{ r ledgerRates }

// ReadNodeRates scans the rates over window (consumptionRates).
func ReadNodeRates(db *sql.DB, window time.Duration) (NodeRates, error) {
	r, err := consumptionRates(db, window)
	return NodeRates{r: r}, err
}

// Consume is the node's consumption rate for the payload, UoP per second; 0
// when it drew none in the window.
func (n NodeRates) Consume(node, payload string) float64 {
	return n.r.consumeByNode[nodePayload{Node: node, Payload: payload}]
}

// Produce is the node's production rate for the payload, UoP per second; 0
// when it made none in the window.
func (n NodeRates) Produce(node, payload string) float64 {
	return n.r.produceByNode[nodePayload{Node: node, Payload: payload}]
}

// ActiveStyles returns the style each process is running, keyed by process ID,
// from the plant-claims mirror (process_styles.is_active, which the
// plant.claims feed carries from the Edge's processes.active_style_id). A
// process with no active style is absent: Core should not guess at one.
func ActiveStyles(db *sql.DB) (map[string]string, error) {
	rows, err := db.Query(
		`SELECT process_id, style_id FROM process_styles WHERE is_active`)
	if err != nil {
		return nil, fmt.Errorf("sourceability: load active styles: %w", err)
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var processID, styleID string
		if err := rows.Scan(&processID, &styleID); err != nil {
			return nil, fmt.Errorf("sourceability: scan active style: %w", err)
		}
		out[processID] = styleID
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sourceability: active styles: %w", err)
	}
	return out, nil
}
