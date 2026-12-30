// Package plantclaims holds Core's mirror of Edge's plant-spec claim set (the
// plant.claims feed, Edge → Core). process_styles and style_claims are replaced
// per process on every message, so they reflect Edge's plant spec at a point in
// time, less what names a node another station holds (one node, one station:
// refuseHeld); the sourceability recompute derives its payload → (process, style)
// dirty index from style_claims. Loader and unloader claims never reach the
// mirror: the Edge publisher sends their seats as the report's Positions,
// mirrored in process_positions for addressing only (ClaimingStationsSQL).
package plantclaims

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"shingo/protocol"
	"shingocore/plantspec"
	"shingocore/store/internal/helpers"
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

// ClaimRow is one node claim under a (process, style), as mirrored. The
// destination fields mirror PlantClaim's: ContainmentDestination is where a
// contained payload's bins divert (blank = unconfigured), PartialDestination
// where an unfinished carrier goes (blank = where a full goes);
// AllowedPayloadCodes is the effective payload set.
//
// The last three are the claim's legs: where it draws from, where it ships, its
// paired position. Blank means the Edge did not report one, which is also what
// an Edge too old to publish them leaves: Core reads both as unknown, never as a
// node named "". The sourceability verdict reads none of them.
// PIN: TestLegColumnsAreNotReadByTheSourceabilityPath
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
	// Refused is each node of the report the mirror did not take because
	// another station holds it (refuseHeld), by node; nil when none was.
	Refused []Refusal
}

// ReplaceProcessFromStation is ReplaceProcess recording which station published
// the process (process_styles.station_uid, where the sourceability feed sends
// its verdicts; "" records NULL, sent to every station) and its positions
// (seats no claim names: loader windows and homes, FG drains; nil clears them),
// in one transaction, which places each cart at a node the station newly
// claims (placeClaimedCarts). It returns the station named before (another: the
// caller logs it, this last write wins), whether the claimed nodes moved and
// the nodes refused: one node, one station (refuseHeld). Under the mirror's
// lock from its first read, of two stations racing to one node one holds it; a
// node it frees asks a station refused there to report again.
// PIN: TestPlantClaims_TwoStationsRacingToOneNodeOneHoldsIt
// PIN: TestPlacement_AClaimUndoneAndMadeAgainPlacesItsCartEachTime
func ReplaceProcessFromStation(db *sql.DB, processID, stationID string, styles []StyleRow, claims []ClaimRow, positions []string, staleGuardConfigGen int64) (out Replaced, err error) {
	tx, err := db.Begin()
	if err != nil {
		return out, fmt.Errorf("plantclaims replace %s: begin: %w", processID, err)
	}
	defer tx.Rollback()
	if err := lockMirror(tx); err != nil {
		return out, fmt.Errorf("plantclaims replace %s: %w", processID, err)
	}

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

	if out.Refused, err = refuseHeld(tx, processID, stationID, claims, positions); err != nil {
		return out, fmt.Errorf("plantclaims replace %s: %w", processID, err)
	}
	claims, positions = withoutRefused(out.Refused, claims, positions)
	after := map[string]bool{}
	for _, c := range claims {
		addClaimedNodes(after, c.CoreNodeName, c.PairedCoreNode)
	}

	if _, err := tx.Exec(`DELETE FROM process_styles WHERE process_id = $1`, processID); err != nil {
		return out, fmt.Errorf("plantclaims replace %s: delete styles: %w", processID, err)
	}
	before, err := deleteClaims(tx, processID)
	if err != nil {
		return out, fmt.Errorf("plantclaims replace %s: delete claims: %w", processID, err)
	}
	positionsBefore, err := replacePositions(tx, processID, positions)
	if err != nil {
		return out, err
	}
	// Between the styles' delete and insert: the mirror holds the other
	// processes only, which cartsAtNewlyClaimed reads.
	carts, err := cartsAtNewlyClaimed(tx, stationID,
		newlyClaimed(out.PreviousStation, stationID, before, positionsBefore, after, positions))
	if err != nil {
		return out, fmt.Errorf("plantclaims replace %s: %w", processID, err)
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

	// swap_mode is NOT NULL with no default, so the INSERT carries it; the
	// forecaster reads it (ClaimRow.IsLoader). The legs are written because the
	// mirror is replaced wholesale: a claim mirrored without them loses them
	// until Edge republishes. They feed the cancel-return policy
	// (store/return_sources.go) and the containment divert (store/containment.go).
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

	if err := placeClaimedCarts(tx, carts); err != nil {
		return out, fmt.Errorf("plantclaims replace %s: %w", processID, err)
	}
	if err := resendRefused(tx, freedNodes(before, positionsBefore, after, positions)); err != nil {
		return out, fmt.Errorf("plantclaims replace %s: %w", processID, err)
	}
	if err := tx.Commit(); err != nil {
		return out, err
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
// DELETE, which returns the positions it removed, and one multi-row INSERT
// only when there are positions. It runs only when a report arrives, which the
// claims digest makes a change.
func replacePositions(tx *sql.Tx, processID string, positions []string) ([]string, error) {
	gone, err := deletePositions(tx, processID)
	if err != nil {
		return nil, fmt.Errorf("plantclaims replace %s: delete positions: %w", processID, err)
	}
	if len(positions) == 0 {
		return gone, nil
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
		return nil, fmt.Errorf("plantclaims replace %s: insert positions: %w", processID, err)
	}
	return gone, nil
}

// deletePositions deletes one process's positions on tx and returns them, from
// the same statement.
func deletePositions(tx *sql.Tx, processID string) ([]string, error) {
	rows, err := tx.Query(`DELETE FROM process_positions WHERE process_id = $1 RETURNING core_node_name`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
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
// its claims name, a claim's position and its paired position (the lift divert
// keys on the node a cart was lifted from), resolved to ids, so a config screen
// can offer processes and persist nodes: a process is what a person points at,
// and what the fence and the door read is nodes. A claim set that changes after a
// save leaves the stored set describing the old topology. The kanban editor
// (www/static/pages/nodes-kanban.js) ticks a process only when all its nodes are
// stored, says how many of one covered in part are, and keeps them through a
// save that does not touch them (TestJSUnits, nodes-group.popup.test.js).
// PIN: TestListProcessNodeOptions_APairedPositionIsAPosition
// A process whose claims name nodes Core does not know contributes fewer nodes;
// one with no resolvable node is omitted.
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

// PairedPositions returns node and every position a claim at node names as its
// pair (style_claims.paired_core_node: an Index press's back), node first, each
// once: the process's positions a swap at node acts on. A node no claim names
// returns node alone. One statement.
// PIN: TestPairedPositions
func PairedPositions(db *sql.DB, node string) ([]string, error) {
	out := []string{node}
	rows, err := db.Query(`SELECT DISTINCT paired_core_node FROM style_claims
		WHERE core_node_name = $1 AND paired_core_node <> '' AND paired_core_node <> $1
		ORDER BY 1`, node)
	if err != nil {
		return nil, fmt.Errorf("plantclaims paired positions of %s: %w", node, err)
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("plantclaims paired positions of %s: scan: %w", node, err)
		}
		out = append(out, p)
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

// ClaimingStationsSQL renders "the stations whose processes claim the node
// nameExpr names", a de-duplicated SELECT of station_uid rows; nameExpr is an SQL
// expression for the node's name ("$1", or an outer row's column). A station
// claims a node through a style_claims row naming it as its own or a paired
// position (the empty scan's predicate, bins.emptyCarrierWhere), or through a
// process_positions row (a seat no claim names: a loader window or home, an FG
// drain), each by process_styles.station_uid. The landing, StationsClaimingNode,
// the lifecycle announcements and the seat judgement (helpers.NodeNotASeatSQL)
// read it, so they agree on who owns a seat. It is helpers.ClaimingStationsSQL,
// re-exported, so helpers' readers need not import this package.
func ClaimingStationsSQL(nameExpr string) string { return helpers.ClaimingStationsSQL(nameExpr) }

// LastArmEdgesSQL is the FROM/WHERE of the last arm's address: every registered
// Edge. Shared by the landing and the lifecycle announcements; the alias is er.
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
// is not counted, and a node with no active style lists nothing. One statement. A claim with no payload lists "": it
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

// LandingAddress is what one read tells the landing about where it goes: the
// stations whose processes claim the node, and the order's own material station
// (its station, or the one a station-unaware order projects to; empty when it
// has none). Plant is the last arm's address, every registered Edge
// (edge_registry), filled only when no station claims the node and the order has
// no station, and nil otherwise, so a landing that has an address pays nothing.
type LandingAddress struct {
	Claiming  []AddressedStation
	Order     AddressedStation
	OrderUUID string
	Plant     []AddressedStation
}

// ResolveLandingAddress reads LandingAddress for a carrier placed at nodeName
// by orderID (0 for a placement with no order), in one statement: the claims
// mirror, the order's station and the last arm's Edges together. The order's
// station is spelled as engine.materialStation spells it: its requester unless
// it is station-unaware, then the station it projects to. The order it names is
// the one helpers.SpeaksAsUUIDSQL answers: itself, except a station-unaware dig
// leg, which names its parent, the station's order. A leg that only moves a
// blocker has no station and lands at no seat, so it is not sent.
// PIN: TestDigLegNotices_TheRetrieveLegSpeaksAsTheStationsOrder
// PIN: TestSpeaksAs_OneAnswerForEveryAsker
func ResolveLandingAddress(q Querier, nodeName string, orderID int64) (LandingAddress, error) {
	rows, err := q.Query(`
		WITH c AS (`+ClaimingStationsSQL("$1")+`),
		     o AS (SELECT CASE WHEN ord.station_unaware THEN ord.projects_to_station_uid
		                 WHEN ord.station_uid <> '' THEN ord.station_uid ELSE ord.requested_by END AS st,
		                  `+helpers.SpeaksAsUUIDSQL("ord", "parent")+` AS edge_uuid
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
