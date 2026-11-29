// Package plantclaims holds the Core mirror of Edge's plant-spec claim set
// (the plant.claims feed, Edge → Core). process_styles + style_claims are a
// pure mirror: the handler replaces a process's rows on every message, so
// the tables reflect Edge's plant spec at a point in time. The dirty index
// the sourceability recompute consumes (payload_code → set of (process,
// style)) is derived here from style_claims.
//
// Loaders/unloaders (manual_swap claims) never reach the claims mirror — they
// are excluded at the publisher and enter the computation as pool supply/demand
// via the loader aggregate, not as style claims. Their seats arrive as the
// report's Positions, mirrored in process_positions for addressing only
// (ClaimingStationsSQL); the sourceability recompute never reads them.
package plantclaims

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"shingo/protocol"
	"shingocore/plantspec"
)

// StyleRow is one (process, style) Edge reports in a plant-claims message.
type StyleRow struct {
	ProcessID string
	StyleID   string
	ConfigGen int64
	// IsActive marks the style the process is currently running, mirrored from
	// Edge's processes.active_style_id. At most one style per process carries
	// it; false for every style when Edge has no active style set, or when the
	// report came from an Edge too old to publish the flag.
	IsActive bool
}

// ClaimRow is one node claim under a (process, style), as mirrored.
// AllowedPayloadCodes is the effective payload set (mirrors
// PlantClaim.AllowedPayloadCodes on the wire).
//
// ContainmentDestination mirrors PlantClaim.ContainmentDestination: where a
// contained payload's bins divert instead of the claim's ordinary FG outbound
// destination; blank = unconfigured.
//
// PartialDestination mirrors PlantClaim.PartialDestination: where the claim's
// carrier goes when it leaves the line unfinished; blank = where a full goes.
//
// The last four are the claim's LEGS — the nodes it draws from, ships to, and
// is paired with. They are mirrored for the demand loop compiler, which needs
// the edges between nodes and not just the nodes; the sourceability recompute
// reads none of them (store/sourceability). Blank
// means the Edge did not report a leg, which is the same value an Edge too old
// to publish them leaves behind — and Core must read both as "unknown", never
// as a node whose name is empty.
type ClaimRow struct {
	ProcessID              string
	StyleID                string
	CoreNodeName           string
	Role                   protocol.ClaimRole
	SwapMode               protocol.SwapMode
	PayloadCode            string
	ContainmentDestination string
	PartialDestination     string
	AllowedPayloadCodes    []string
	UOPCapacity            int
	ReorderPoint           int
	Seq                    int
	InboundSource          string
	OutboundDestination    string
	PairedCoreNode         string
}

// IsLoader is the loader question for a mirrored claim, asked through the one
// Core derivation (plantspec.Claim.IsLoader) rather than by mode name: the mode
// field is the storage for the fact, not the question.
func (c ClaimRow) IsLoader() bool {
	return plantspec.Claim{SwapMode: string(c.SwapMode)}.IsLoader()
}

// DemandLevel is the claim's level, the Edge's rule (protocol.ClaimDemandLevel):
// a consume claim's reorder point, a produce claim's capacity unless its reorder
// point is earlier than full. 0 is no level.
func (c ClaimRow) DemandLevel() int {
	return protocol.ClaimDemandLevel(c.Role, c.ReorderPoint, c.UOPCapacity)
}

// ReplaceProcess replaces the mirror for one process in a single transaction.
// Every message is authoritative for its process, so this DELETEs the process's
// existing rows (process_styles + style_claims) then re-inserts the reported
// set. staleGuardConfigGen, when > 0, aborts the replace if the mirror already
// holds a NEWER config_gen for this process — so an out-of-order (older)
// snapshot landing after a newer one is dropped, not applied.
//
// styles with no sourceability-relevant claims still get a process_styles row
// (so an all-styles recompute knows the style exists) and an empty claim set.
func ReplaceProcess(db *sql.DB, processID string, styles []StyleRow, claims []ClaimRow, staleGuardConfigGen int64) error {
	_, err := ReplaceProcessFromStation(db, processID, "", styles, claims, nil, staleGuardConfigGen)
	return err
}

// Replaced is what a replace found and changed in one process's mirror.
type Replaced struct {
	// PreviousStation is the station the mirror named before ("" when none).
	PreviousStation string
	// ClaimedNodesMoved is whether who claims which node changed: the set of
	// nodes the claims name (own and paired), or the station that claims them.
	// It is what the node lists of the other stations carry
	// (ClaimedElsewhere), so a report that moves only a part or a level is
	// false here.
	ClaimedNodesMoved bool
}

// ReplaceProcessFromStation is ReplaceProcess recording WHICH station published
// the process: process_styles.station_uid, the address the sourceability feed
// sends that process's verdicts to. stationID "" records NULL — the station is
// unknown, and the feed then sends the process to every station, as before.
//
// It returns what it replaced (Replaced): the station the mirror named for this
// process BEFORE the replace, and whether the claimed nodes moved, read off
// the claims' own DELETE at no statement. A different, non-empty previous
// station means two stations are publishing one process: the caller logs it,
// and this write — the last writer — is what the mirror keeps.
//
// positions are the report's Positions (the seats the process binds at that no
// claim names: loader windows and homes, FG drains), mirrored in
// process_positions in the same transaction; nil clears them. Their station is
// the process's process_styles.station_uid, like the claims'.
func ReplaceProcessFromStation(db *sql.DB, processID, stationID string, styles []StyleRow, claims []ClaimRow, positions []string, staleGuardConfigGen int64) (out Replaced, err error) {
	tx, err := db.Begin()
	if err != nil {
		return out, fmt.Errorf("plantclaims replace %s: begin: %w", processID, err)
	}
	defer tx.Rollback()

	var prev sql.NullString
	if err := tx.QueryRow(
		`SELECT MAX(station_uid) FROM process_styles WHERE process_id = $1`, processID,
	).Scan(&prev); err != nil {
		return out, fmt.Errorf("plantclaims replace %s: read station: %w", processID, err)
	}
	out.PreviousStation = prev.String

	if staleGuardConfigGen > 0 {
		var have sql.NullInt64
		if err := tx.QueryRow(
			`SELECT MAX(config_gen) FROM process_styles WHERE process_id = $1`, processID,
		).Scan(&have); err != nil {
			return out, fmt.Errorf("plantclaims replace %s: stale-guard read: %w", processID, err)
		}
		if have.Valid && have.Int64 > staleGuardConfigGen {
			// A newer snapshot already landed for this process. Drop this one.
			return out, nil
		}
	}

	if _, err := tx.Exec(`DELETE FROM process_styles WHERE process_id = $1`, processID); err != nil {
		return out, fmt.Errorf("plantclaims replace %s: delete styles: %w", processID, err)
	}
	before, err := deleteClaims(tx, processID)
	if err != nil {
		return out, fmt.Errorf("plantclaims replace %s: delete claims: %w", processID, err)
	}
	if err := replacePositions(tx, processID, positions); err != nil {
		return out, err
	}

	for _, s := range styles {
		if _, err := tx.Exec(
			`INSERT INTO process_styles (process_id, style_id, config_gen, is_active, station_uid)
			 VALUES ($1, $2, $3, $4, NULLIF($5, ''))`,
			s.ProcessID, s.StyleID, s.ConfigGen, s.IsActive, stationID,
		); err != nil {
			return out, fmt.Errorf("plantclaims replace %s: insert style %s: %w", processID, s.StyleID, err)
		}
	}

	// swap_mode HAS ONE CORE READER. sourceability's claims read
	// (store/sourceability/read.go, loadStylesAndClaims) scans it into
	// ClaimRow.SwapMode, and ClaimRow.IsLoader turns it into the forecaster's
	// skip of loader claims (engine/forecaster.go). An earlier version of this
	// comment called it write-only; it never was (the A9 census, 2026-11-20).
	//
	// The INSERT must carry it in any case: the column is `swap_mode TEXT NOT
	// NULL` with NO DEFAULT, so omitting it fails every plant-claims replace
	// with a not-null violation and the mirror stops ingesting.
	//
	// Note the wire already excludes loaders: the Edge publisher skips
	// IsLoaderNode() claims ("pool, not claims"), so manual_swap never reaches
	// this column in the first place.
	//
	// THE FOUR LEG COLUMNS BELOW have readers too: the cancel-return
	// policy (store/return_sources.go) reads inbound_source and
	// outbound_destination to know where a line's bins come from and its
	// empties go, and the containment divert (store/containment.go) reads
	// outbound_destination to scope itself to the claim's own flow. The
	// sourceability path still must not, and legs_not_read_test.go names the
	// sanctioned readers so the next one lands flagged. They are written
	// because the mirror is REPLACED WHOLESALE on every message:
	// there is no later pass that could fill them in, so a claim mirrored
	// without its legs is a claim whose legs are lost until Edge happens to
	// republish that process. v118 gives them an empty-string default, so unlike
	// swap_mode they could be dropped from this INSERT later without breaking
	// ingestion.
	styleInsert, err := tx.Prepare(
		`INSERT INTO style_claims
		 (process_id, style_id, core_node_name, role, swap_mode, payload_code,
		  containment_destination, allowed_payload_codes, uop_capacity, reorder_point, seq,
		  inbound_source, outbound_destination, paired_core_node,
		  partial_destination)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`)
	if err != nil {
		return out, fmt.Errorf("plantclaims replace %s: prepare claim insert: %w", processID, err)
	}
	defer styleInsert.Close()

	for _, c := range claims {
		allowed, err := json.Marshal(c.AllowedPayloadCodes)
		if err != nil {
			return out, fmt.Errorf("plantclaims replace %s: marshal allowed for %s: %w", processID, c.CoreNodeName, err)
		}
		if c.AllowedPayloadCodes == nil {
			allowed = []byte("[]")
		}
		if _, err := styleInsert.Exec(
			c.ProcessID, c.StyleID, c.CoreNodeName, string(c.Role), string(c.SwapMode),
			c.PayloadCode, c.ContainmentDestination, string(allowed), c.UOPCapacity, c.ReorderPoint, c.Seq,
			c.InboundSource, c.OutboundDestination, c.PairedCoreNode,
			c.PartialDestination,
		); err != nil {
			return out, fmt.Errorf("plantclaims replace %s: insert claim %s: %w", processID, c.CoreNodeName, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return out, err
	}
	after := map[string]bool{}
	for _, c := range claims {
		addClaimedNodes(after, c.CoreNodeName, c.PairedCoreNode)
	}
	out.ClaimedNodesMoved = !maps.Equal(before, after) || (len(after) > 0 && out.PreviousStation != stationID)
	return out, nil
}

// deleteClaims deletes one process's claims on tx and returns the nodes they
// named, from the same statement.
func deleteClaims(tx *sql.Tx, processID string) (map[string]bool, error) {
	rows, err := tx.Query(`DELETE FROM style_claims WHERE process_id = $1
		RETURNING core_node_name, paired_core_node`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var own, paired string
		if err := rows.Scan(&own, &paired); err != nil {
			return nil, err
		}
		addClaimedNodes(out, own, paired)
	}
	return out, rows.Err()
}

// addClaimedNodes adds the nodes one claim names to set.
func addClaimedNodes(set map[string]bool, names ...string) {
	for _, n := range names {
		if n != "" {
			set[n] = true
		}
	}
}

// replacePositions replaces one process's process_positions rows on tx: one
// DELETE, and one multi-row INSERT only when there are positions. The
// replace runs only when a report arrives, which the claims digest makes a
// change (Lane 0 item 6: "+1 mirror table and its write on change").
func replacePositions(tx *sql.Tx, processID string, positions []string) error {
	if _, err := tx.Exec(`DELETE FROM process_positions WHERE process_id = $1`, processID); err != nil {
		return fmt.Errorf("plantclaims replace %s: delete positions: %w", processID, err)
	}
	if len(positions) == 0 {
		return nil
	}
	values := make([]string, 0, len(positions))
	args := make([]any, 0, len(positions)+1)
	args = append(args, processID)
	for _, p := range positions {
		args = append(args, p)
		values = append(values, fmt.Sprintf("($1, $%d)", len(args)))
	}
	if _, err := tx.Exec(`INSERT INTO process_positions (process_id, core_node_name) VALUES `+
		strings.Join(values, ", ")+` ON CONFLICT DO NOTHING`, args...); err != nil {
		return fmt.Errorf("plantclaims replace %s: insert positions: %w", processID, err)
	}
	return nil
}

// WipeAll deletes every mirror row. No production code calls it: Core never
// wipes the mirror, and a full snapshot is one message per process, each
// replacing only that process's rows (ReplaceProcessFromStation). Its one
// caller is TestHandlePlantClaims_MirrorRebuildAfterWipe, through
// store.WipePlantClaims, which wipes to stand in for a late-joining Core's
// empty mirror. Safe on an empty mirror.
func WipeAll(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("plantclaims wipe: begin: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM style_claims`); err != nil {
		return fmt.Errorf("plantclaims wipe: claims: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM process_styles`); err != nil {
		return fmt.Errorf("plantclaims wipe: styles: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM process_positions`); err != nil {
		return fmt.Errorf("plantclaims wipe: positions: %w", err)
	}
	return tx.Commit()
}

// ProcessKey is the (process, style) pair — the sourceability computation key.
type ProcessKey struct {
	ProcessID string
	StyleID   string
}

// ProcessNodeRef is one Core node a process's claims name.
type ProcessNodeRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// ProcessNodeOption is one process and the Core nodes its claims resolve to —
// the shape a config editor needs to let a person pick a PROCESS while what gets
// stored is NODES.
type ProcessNodeOption struct {
	ProcessID string           `json:"process_id"`
	Nodes     []ProcessNodeRef `json:"nodes"`
}

// ListProcessNodeOptions returns every process in the mirror with the Core nodes
// its claims name, resolved to ids.
//
// It exists so a config screen can offer processes and PERSIST NODES. That
// asymmetry is the round-1 ruling and it is not cosmetic: a process is what a
// person points at, and what the fence and the door read is nodes. Resolving here,
// at config time, is one read of the claim mirror for the whole save.
//
// The consequence is stated rather than hidden: a claim set that changes AFTER a
// save leaves the stored node set describing the old topology. That is the same
// bargain every resolved-at-save reference in this system makes, and the answer
// is the editor showing what is stored, not a re-resolve nobody asked for.
//
// A claim's paired and second paired positions are its positions too: the lift
// divert keys on the node a cart was lifted from, so a supports set saved without
// them would not serve the carts lifted there. Pin:
// TestListProcessNodeOptions_APairedPositionIsAPosition.
//
// A process whose claims name nodes Core has never heard of contributes an entry
// with fewer nodes than it has claims; a process with no resolvable node at all
// is omitted, because an option that can select nothing is not an option.
func ListProcessNodeOptions(db *sql.DB) ([]ProcessNodeOption, error) {
	rows, err := db.Query(`
		SELECT DISTINCT sc.process_id, n.id, n.name
		FROM style_claims sc
		CROSS JOIN LATERAL (VALUES (sc.core_node_name), (sc.paired_core_node)) AS p(name)
		JOIN nodes n ON n.name = p.name
		ORDER BY sc.process_id, n.name`)
	if err != nil {
		return nil, fmt.Errorf("plantclaims process node options: query: %w", err)
	}
	defer rows.Close()

	var out []ProcessNodeOption
	for rows.Next() {
		var processID, nodeName string
		var nodeID int64
		if err := rows.Scan(&processID, &nodeID, &nodeName); err != nil {
			return nil, fmt.Errorf("plantclaims process node options: scan: %w", err)
		}
		if n := len(out); n > 0 && out[n-1].ProcessID == processID {
			out[n-1].Nodes = append(out[n-1].Nodes, ProcessNodeRef{ID: nodeID, Name: nodeName})
			continue
		}
		out = append(out, ProcessNodeOption{
			ProcessID: processID,
			Nodes:     []ProcessNodeRef{{ID: nodeID, Name: nodeName}},
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("plantclaims process node options: rows: %w", err)
	}
	return out, nil
}

// ProcessesByNode maps each Core node name to the processes whose setup names
// it — the claims' own nodes (style_claims) and the positions no claim names,
// such as loader windows (process_positions) — sorted, each once. The inverse
// of ListProcessNodeOptions, for the boards that label a node, an order or a
// carrier with the process it belongs to. A node shared by two processes maps
// to both; a node no process names is absent.
func ProcessesByNode(db *sql.DB) (map[string][]string, error) {
	rows, err := db.Query(`
		SELECT core_node_name, process_id FROM style_claims
		UNION
		SELECT core_node_name, process_id FROM process_positions
		ORDER BY 1, 2`)
	if err != nil {
		return nil, fmt.Errorf("plantclaims processes by node: %w", err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var node, process string
		if err := rows.Scan(&node, &process); err != nil {
			return nil, fmt.Errorf("plantclaims processes by node: scan: %w", err)
		}
		out[node] = append(out[node], process)
	}
	return out, rows.Err()
}

// ProcessStations maps each process to the station that published it
// (process_styles.station_uid). A process with no recorded station is absent:
// the sourceability feed sends those to every station.
func ProcessStations(db *sql.DB) (map[string]string, error) {
	rows, err := db.Query(`SELECT process_id, MAX(station_uid) FROM process_styles
		WHERE station_uid IS NOT NULL GROUP BY process_id`)
	if err != nil {
		return nil, fmt.Errorf("plantclaims process stations: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var process, station string
		if err := rows.Scan(&process, &station); err != nil {
			return nil, fmt.Errorf("plantclaims process stations: scan: %w", err)
		}
		out[process] = station
	}
	return out, rows.Err()
}

// ClaimingStationsSQL is the ONE spelling of "the stations whose processes
// claim the node nameExpr names", as a SELECT of station_uid rows, de-duplicated
// (UNION). nameExpr is an SQL expression for the node's name: "$1" for a read
// by name, or a column of an outer row (the lifecycle announcements' RETURNING,
// bins.LifecycleAddressSQL). Two sources, both publishing station from
// process_styles.station_uid:
//   - a style_claims row naming the node as its own position or as one of a
//     press-index cell's paired positions (a station binds at those too, after a
//     changeover creates the row: Lane H, H.3; DESIGN-H §4; DECISIONS D9; the
//     same predicate as the empty scan's, bins.emptyCarrierWhere);
//   - a process_positions row: a seat the process binds at that no claim names,
//     a loader window or home or an FG drain (the report's Positions; Lane 0
//     item 6, closing DESIGN-H §4's S1).
//
// The landing (ResolveLandingAddress), StationsClaimingNode and the lifecycle
// announcements all read it, so they cannot disagree about who owns a seat.
func ClaimingStationsSQL(nameExpr string) string {
	return `SELECT ps.station_uid FROM style_claims sc
		  JOIN process_styles ps ON ps.process_id = sc.process_id AND ps.style_id = sc.style_id
		 WHERE ` + nameExpr + ` IN (sc.core_node_name, sc.paired_core_node)
		   AND ps.station_uid IS NOT NULL
		UNION
		SELECT ps.station_uid FROM process_positions pp
		  JOIN process_styles ps ON ps.process_id = pp.process_id
		 WHERE pp.core_node_name = ` + nameExpr + ` AND ps.station_uid IS NOT NULL`
}

// LastArmEdgesSQL is the FROM/WHERE of the last arm's address: every registered
// Edge (RULINGS-C2c-run-through §4). Shared by the landing and the lifecycle
// announcements; the alias is er.
const LastArmEdgesSQL = `FROM edge_registry er WHERE er.station_uid <> ''`

// StationsClaimingNode lists the stations whose processes claim a node, from
// the mirror (ClaimingStationsSQL), sorted. One statement. A node no process
// claims, or one claimed only by processes with no recorded station, lists
// none.
func StationsClaimingNode(db *sql.DB, nodeName string) ([]string, error) {
	rows, err := db.Query(`SELECT station_uid FROM (`+ClaimingStationsSQL("$1")+`) c ORDER BY station_uid`, nodeName)
	if err != nil {
		return nil, fmt.Errorf("plantclaims stations claiming %s: %w", nodeName, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var station string
		if err := rows.Scan(&station); err != nil {
			return nil, fmt.Errorf("plantclaims stations claiming %s: scan: %w", nodeName, err)
		}
		out = append(out, station)
	}
	return out, rows.Err()
}

// PayloadCarriers is one part a node's claims run, with the carrier types
// payload_bin_types names for it: nil when it names none, which is the
// carrier rule's "no rows, no rule" (domain.BinTypeRule).
type PayloadCarriers struct {
	PayloadCode  string
	BinTypeIDs   []int64
	BinTypeCodes []string
}

// PayloadCarriersAt lists the parts the claims at node run NOW, under the
// style active at the node's process (process_styles.is_active, the join
// store.ReturnSourcesForPayload makes), a claim's payload and its allowed set,
// each with its carrier types, in code order. A claim under an inactive style
// is not counted, and a node with no active style lists nothing (owner,
// 2026-11-12, U3). One statement. A claim with no payload lists "": it
// constrains nothing. The bins page's hand move reads it to warn, never to
// refuse (service.BinService.CarrierTypeWarning).
func PayloadCarriersAt(db *sql.DB, node string) ([]PayloadCarriers, error) {
	rows, err := db.Query(`
		SELECT c.code, pbt.bin_type_id, bt.code
		  FROM (SELECT DISTINCT x.code
		          FROM style_claims sc
		          JOIN process_styles ps
		            ON ps.process_id = sc.process_id AND ps.style_id = sc.style_id AND ps.is_active
		          CROSS JOIN LATERAL (
		            SELECT sc.payload_code AS code
		            UNION SELECT jsonb_array_elements_text(COALESCE(NULLIF(sc.allowed_payload_codes, ''), '[]')::jsonb)
		          ) x
		         WHERE sc.core_node_name = $1) c
		  LEFT JOIN payloads p ON p.code = c.code
		  LEFT JOIN payload_bin_types pbt ON pbt.payload_id = p.id
		  LEFT JOIN bin_types bt ON bt.id = pbt.bin_type_id
		 ORDER BY c.code, bt.code`, node)
	if err != nil {
		return nil, fmt.Errorf("plantclaims payload carriers at %s: %w", node, err)
	}
	defer rows.Close()
	var out []PayloadCarriers
	for rows.Next() {
		var code string
		var typeID sql.NullInt64
		var typeCode sql.NullString
		if err := rows.Scan(&code, &typeID, &typeCode); err != nil {
			return nil, fmt.Errorf("plantclaims payload carriers at %s: scan: %w", node, err)
		}
		if len(out) == 0 || out[len(out)-1].PayloadCode != code {
			out = append(out, PayloadCarriers{PayloadCode: code})
		}
		if typeID.Valid {
			last := &out[len(out)-1]
			last.BinTypeIDs = append(last.BinTypeIDs, typeID.Int64)
			last.BinTypeCodes = append(last.BinTypeCodes, typeCode.String)
		}
	}
	return out, rows.Err()
}

// Querier is a *sql.DB or a *sql.Tx.
type Querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// AddressedStation is a station a landing could go to.
type AddressedStation struct {
	StationID string
}

// LandingAddress is what one read tells the landing about where it goes
// (Lane H, H.3): the stations whose processes claim the node, and the order's
// own material station (its station, or the one a station-unaware order
// projects to; empty when it has none).
//
// Plant is the last arm's address (RULINGS-C2c-run-through §4, D19's reach
// gap): every registered Edge (edge_registry), filled ONLY when no station
// claims the node and the order has no station, and nil otherwise, so a
// landing that has an address pays nothing for it.
type LandingAddress struct {
	Claiming  []AddressedStation
	Order     AddressedStation
	OrderUUID string
	Plant     []AddressedStation
}

// ResolveLandingAddress reads LandingAddress for a carrier placed at nodeName
// by orderID (0 for a placement with no order). ONE statement, the "+1 mirror
// read per arrival at a non-storage node" the brief names: the claims mirror,
// and the order's station together, so the fallback costs nothing more. The
// last arm's
// Edges (Plant) come in the same statement, so it costs nothing either.
//
// The order's station is spelled as engine.materialStation spells it: the
// order's requester (its station, or the Core actor that asked) unless it is
// station-unaware, then the station it projects to. An aware actor's order
// therefore names its actor here, as it did when the actor sat in the station
// column, and does not fall to the plant arm.
//
// The order it names is spelled as engine.materialNotice names it: the order
// itself, except a station-unaware child that projects to a station (a dig's
// retrieve leg, the leg that brings the station's own bin), which names its
// parent, the station's order, whose row the Edge holds. One hop: a retrieve
// leg's parent is the finder's order, and a child never reaches the finder
// (TestCompoundChild_StaysOutOfTheSourceFinder). A leg that only moves a
// blocker projects to nobody and names itself. Pinned by
// TestDigLegNotices_TheRetrieveLegSpeaksAsTheStationsOrder (engine).
func ResolveLandingAddress(q Querier, nodeName string, orderID int64) (LandingAddress, error) {
	rows, err := q.Query(`
		WITH c AS (`+ClaimingStationsSQL("$1")+`),
		     o AS (SELECT CASE WHEN ord.station_unaware THEN ord.projects_to_station_uid
		                 WHEN ord.station_uid <> '' THEN ord.station_uid ELSE ord.requested_by END AS st,
		                  CASE WHEN ord.station_unaware AND ord.projects_to_station_uid <> ''
		                       THEN COALESCE(parent.edge_uuid, ord.edge_uuid) ELSE ord.edge_uuid END AS edge_uuid
		             FROM orders ord LEFT JOIN orders parent ON parent.id = ord.parent_order_id
		            WHERE ord.id = $2)
		SELECT 'claim', c.station_uid, ''
		  FROM c
		UNION ALL
		SELECT 'order', o.st, o.edge_uuid
		  FROM o
		UNION ALL
		SELECT 'plant', er.station_uid, ''
		  `+LastArmEdgesSQL+`
		   AND NOT EXISTS (SELECT 1 FROM c)
		   AND NOT EXISTS (SELECT 1 FROM o WHERE COALESCE(o.st, '') <> '')
		ORDER BY 1, 2`, nodeName, orderID)
	if err != nil {
		return LandingAddress{}, fmt.Errorf("plantclaims landing address %s: %w", nodeName, err)
	}
	defer rows.Close()
	var out LandingAddress
	for rows.Next() {
		var kind, uuid string
		var st AddressedStation
		if err := rows.Scan(&kind, &st.StationID, &uuid); err != nil {
			return LandingAddress{}, fmt.Errorf("plantclaims landing address %s: scan: %w", nodeName, err)
		}
		switch kind {
		case "order":
			out.Order, out.OrderUUID = st, uuid
		case "plant":
			out.Plant = append(out.Plant, st)
		default:
			out.Claiming = append(out.Claiming, st)
		}
	}
	return out, rows.Err()
}
