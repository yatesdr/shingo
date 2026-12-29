// claims.go — style_node_claims persistence: which Core nodes a style needs
// material from. Function names carry the Claim suffix to tell them from the
// package's style, process, changeover and node functions.

package processes

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"

	"shingo/protocol"
	"shingo/shared/claimrules"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/store/internal/capacity"
	"shingoedge/store/internal/helpers"
)

// NodeClaim and NodeClaimInput are aliases of the domain claim types. A claim
// says a style needs a Core node with a payload, a role (consume: full bins
// in, empties out; produce: empties in, filled bins out) and a swap mode
// (protocol.SwapMode; UpsertClaim refuses one outside
// protocol.ConfigurableSwapModes).
// Routing reads in one direction, from where inbound material is picked up to
// where outbound material is dropped:
//
//	InboundSource → InboundStaging → CoreNodeName → OutboundStaging → OutboundDestination
type (
	NodeClaim      = domain.NodeClaim
	NodeClaimInput = domain.NodeClaimInput
)

// claimSelect names the claim columns in scan order. The claim's UOP capacity
// is no column (Edge v60 dropped it): it is resolved from the payload catalog
// on every read (capacity.SQL), and its part's pieces per cycle beside it the
// same way (capacity.PiecesPerCycleSQL).
var claimSelect = `id, style_id, core_node_name, role, swap_mode, payload_code,
	` + capacity.SQL("style_node_claims") + `, ` + capacity.PiecesPerCycleSQL("style_node_claims") + `,
	reorder_point, auto_reorder, inbound_staging, outbound_staging,
	inbound_source, outbound_destination, containment_destination, partial_destination, curtain_required, strict_pack, pack_tolerance_pct, hold_limit, allowed_payload_codes,
	keep_staged_node, paired_core_node, auto_confirm, sequence,
	lineside_soft_threshold,
	reuse_compatible_bins, auto_push, below_reorder_since, created_at,
	changeover_evac_nodes,
	refill_by, key_route, key_task, changeover_carryover_disposition, changeover_paired_staging,
	source, called_by, updated_at, retired_at, source_preset_id, source_preset_version`

// liveClaims is the WHERE fragment for "claims that still drive anything":
// every LIST and by-(style, node) read applies it, so a retired claim reads
// as absent exactly the way a deleted one did. GetClaim (by id) deliberately
// does not — it resolves an id somebody already holds, which is how a
// changeover's history label keeps rendering after the claim is gone.
const liveClaims = ` retired_at IS NULL`

func scanNodeClaim(scanner interface{ Scan(...any) error }) (NodeClaim, error) {
	var c NodeClaim
	var resolvedCapacity, resolvedPiecesPerCycle int
	var createdAt, allowedJSON, evacNodesJSON, keyRouteJSON string
	var belowSince, updatedAt, retiredAt sql.NullString
	var presetID, presetVersion sql.NullInt64
	if err := scanner.Scan(&c.ID, &c.StyleID, &c.CoreNodeName, &c.Role, &c.SwapMode, &c.PayloadCode,
		&resolvedCapacity, &resolvedPiecesPerCycle, &c.ReorderPoint, &c.AutoReorder, &c.InboundStaging, &c.OutboundStaging,
		&c.InboundSource, &c.OutboundDestination, &c.ContainmentDestination, &c.PartialDestination, &c.CurtainRequired, &c.StrictPack, &c.PackTolerancePct, &c.HoldLimit, &allowedJSON,
		&c.KeepStagedNode, &c.PairedCoreNode, &c.AutoConfirm, &c.Sequence,
		&c.LinesideSoftThreshold,
		&c.ReuseCompatibleBins, &c.AutoPush, &belowSince, &createdAt,
		&evacNodesJSON,
		&c.RefillBy, &keyRouteJSON, &c.KeyTask, &c.ChangeoverCarryoverDisposition, &c.ChangeoverPairedStaging,
		&c.Source, &c.CalledBy, &updatedAt, &retiredAt, &presetID, &presetVersion); err != nil {
		return c, err
	}
	c.UOPCapacity = capacity.Resolved(resolvedCapacity, c.PayloadCode)
	c.PiecesPerCycle = capacity.PiecesPerCycle(resolvedPiecesPerCycle)
	c.UpdatedAt = helpers.ScanTimePtr(updatedAt)
	c.RetiredAt = helpers.ScanTimePtr(retiredAt)
	if presetID.Valid {
		v := presetID.Int64
		c.SourcePresetID = &v
	}
	if presetVersion.Valid {
		v := int(presetVersion.Int64)
		c.SourcePresetVersion = &v
	}
	// NULL means "not below", which is the ordinary state — a zero time would
	// read as an episode that opened at the epoch.
	if belowSince.Valid && belowSince.String != "" {
		if t := helpers.ScanTime(belowSince.String); !t.IsZero() {
			c.BelowReorderSince = &t
		}
	}
	c.CreatedAt = helpers.ScanTime(createdAt)
	if allowedJSON != "" {
		_ = json.Unmarshal([]byte(allowedJSON), &c.AllowedPayloadCodes)
	}
	if evacNodesJSON != "" {
		_ = json.Unmarshal([]byte(evacNodesJSON), &c.ChangeoverEvacNodes)
	}
	if keyRouteJSON != "" {
		_ = json.Unmarshal([]byte(keyRouteJSON), &c.KeyRoute)
	}
	logUnreachableProduceReorderPoint(c)
	logStrictPackWithoutPack(c)
	return c, nil
}

// strictNoPackLogged keeps logStrictPackWithoutPack to one line per claim and
// part: the scan runs on every claim read, the counter tick's included.
var strictNoPackLogged sync.Map

// logStrictPackWithoutPack says so when a produce claim carries strict_pack
// and its part has no pack (the catalog's capacity is 0, or the catalog has no
// row for it): the strict arm needs a pack to cap at (domain
// NodeClaim.StrictPackApplies), so the claim's bins count on past any pack as if the
// flag were off. Once per claim and part for the process's life; a claim that
// later reads a pack and then loses it again is not logged twice. The scan is
// the seam for the same reason as logUnreachableProduceReorderPoint: it is
// where a row becomes a claim, and every reader of the flag reads through it.
func logStrictPackWithoutPack(c NodeClaim) {
	if !c.StrictPack || c.Role != protocol.ClaimRoleProduce || c.UOPCapacity > 0 {
		return
	}
	if _, seen := strictNoPackLogged.LoadOrStore(strictNoPackKey{c.ID, c.PayloadCode}, struct{}{}); seen {
		return
	}
	log.Printf("claim %d (%s): strict_pack is on but part %q has no pack (catalog capacity %d), so its "+
		"bins are not capped and count on as if strict_pack were off. Sync the payload's capacity from Core "+
		"or turn strict_pack off.",
		c.ID, c.CoreNodeName, c.PayloadCode, c.UOPCapacity)
}

// strictNoPackKey names one claim's part for logStrictPackWithoutPack.
type strictNoPackKey struct {
	id   int64
	part string
}

// logUnreachableProduceReorderPoint says so when a produce claim's reorder
// point is at or above capacity, a count a filling cell cannot reach:
// domain.NodeClaim.DemandLevel decides at capacity instead, and this line keeps
// that from being silent. Nothing refuses the save, because the number is only
// wrong against a catalog capacity Core can move. It logs per claim read (the
// scan is where a row becomes a claim), not per evaluator pass. A capacity of
// 0 is a payload the catalog has no row for, which the capacity package
// already logs once per payload code.
func logUnreachableProduceReorderPoint(c NodeClaim) {
	if c.Role != protocol.ClaimRoleProduce || c.UOPCapacity <= 0 {
		return
	}
	if c.ReorderPoint <= 0 || c.ReorderPoint < c.UOPCapacity {
		return
	}
	log.Printf("claim %d (%s): produce reorder_point=%d is at or above the payload's capacity %d, "+
		"a count the bin can never reach — the cell decides at %d instead. Set a reorder point "+
		"below capacity to have it ask earlier than full.",
		c.ID, c.CoreNodeName, c.ReorderPoint, c.UOPCapacity, c.UOPCapacity)
}

// ListClaimsByContainmentDest returns every live claim whose containment
// destination is dest. The containment screen's release path uses it to find
// the claim whose ordinary outbound is where a verified bin goes; more than
// one DISTINCT outbound among the rows is an ambiguity the caller refuses
// (the same rule the Core divert applies).
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func ListClaimsByContainmentDest(db *sql.DB, dest string) ([]NodeClaim, error) {
	rows, err := db.Query(`SELECT `+claimSelect+`
		FROM style_node_claims
		WHERE containment_destination = ?
		AND style_id IN (SELECT id FROM styles WHERE deleted_at IS NULL) AND`+liveClaims+`
		ORDER BY sequence, core_node_name`, dest)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NodeClaim
	for rows.Next() {
		c, err := scanNodeClaim(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListContainmentClaimsForPayload returns every live claim bound to a payload
// that declares a containment destination — the recall path's work list: for
// each claim, bins of that payload sitting at the claim's outbound get walked
// into containment.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func ListContainmentClaimsForPayload(db *sql.DB, payloadCode string) ([]NodeClaim, error) {
	rows, err := db.Query(`SELECT `+claimSelect+`
		FROM style_node_claims
		WHERE payload_code = ? AND containment_destination <> ''
		AND style_id IN (SELECT id FROM styles WHERE deleted_at IS NULL) AND`+liveClaims+`
		ORDER BY sequence, core_node_name`, payloadCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NodeClaim
	for rows.Next() {
		c, err := scanNodeClaim(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListAllContainmentClaims returns every live claim that declares a
// containment destination, across all styles. The containment screen groups
// its nodes from this: each distinct containment destination is a screen
// section, each claim its outbound release target.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func ListAllContainmentClaims(db *sql.DB) ([]NodeClaim, error) {
	rows, err := db.Query(`SELECT ` + claimSelect + `
		FROM style_node_claims
		WHERE containment_destination <> ''
		AND style_id IN (SELECT id FROM styles WHERE deleted_at IS NULL) AND` + liveClaims + `
		ORDER BY containment_destination, sequence, core_node_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NodeClaim
	for rows.Next() {
		c, err := scanNodeClaim(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListProduceContainmentDestinations returns, per process id, the first
// containment destination its live styles' PRODUCE claims declare: the
// Quality Hold toggle's derived state (service ProcessService.ContainmentState
// says what a disagreement shows). Only produce rows count: the divert scopes
// to FG-bound legs, which ride produce claims.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func ListProduceContainmentDestinations(db DBTX) (map[int64]string, error) {
	rows, err := db.Query(`SELECT s.process_id, c.containment_destination
		FROM style_node_claims c
		JOIN styles s ON s.id = c.style_id
		WHERE s.deleted_at IS NULL AND` + liveClaims + `
		AND c.role = 'produce' AND c.containment_destination <> ''
		ORDER BY s.process_id, c.sequence, c.core_node_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var processID int64
		var dest string
		if err := rows.Scan(&processID, &dest); err != nil {
			return nil, err
		}
		if _, seen := out[processID]; !seen {
			out[processID] = dest
		}
	}
	return out, rows.Err()
}

// SetContainmentDestination writes dest, "" to clear it, as the containment
// destination of every live produce claim of the process's live styles, with
// who wrote it and when; a claim already there is left alone. One statement,
// and no other column of the row: a row the claim write would refuse for some
// other field takes the Quality Hold switch like any other. The caller asks
// Core's list about dest.
// PIN: TestProcessContainment_WritesItsOneColumn
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func SetContainmentDestination(db DBTX, processID int64, dest, calledBy string) error {
	_, err := db.Exec(`UPDATE style_node_claims
		SET containment_destination = ?1, called_by = ?2, updated_at = datetime('now')
		WHERE role = 'produce' AND containment_destination <> ?1 AND`+liveClaims+`
		  AND style_id IN (SELECT id FROM styles WHERE process_id = ?3 AND`+liveStyles+`)`, dest, calledBy, processID)
	return err
}

// ListClaims returns every live claim for a style.
func ListClaims(db DBTX, styleID int64) ([]NodeClaim, error) {
	rows, err := db.Query(`SELECT `+claimSelect+`
		FROM style_node_claims WHERE style_id=? AND`+liveClaims+` ORDER BY sequence, core_node_name`, styleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NodeClaim
	for rows.Next() {
		c, err := scanNodeClaim(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListLiveClaimsByProcess returns every live claim on every live style of one
// process in one query, ordered by style then (sequence, core_node_name), the
// per-style order ListClaims gives, so a per-process reader (the plant-claims
// publisher) issues no ListClaims per style. The style filter is a semi-join,
// not a JOIN, so claimSelect and scanNodeClaim are reused verbatim (both tables
// carry id and created_at). A retired style's claims do not reach Core
// (liveStyles), and a retired claim reads as absent (liveClaims).
func ListLiveClaimsByProcess(db *sql.DB, processID int64) ([]NodeClaim, error) {
	rows, err := db.Query(`SELECT `+claimSelect+`
		FROM style_node_claims
		WHERE style_id IN (SELECT id FROM styles WHERE process_id = ? AND`+liveStyles+`)
		  AND`+liveClaims+`
		ORDER BY style_id, sequence, core_node_name`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NodeClaim
	for rows.Next() {
		c, err := scanNodeClaim(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetClaim returns a single claim by id, on the store or a transaction.
func GetClaim(db DBTX, id int64) (*NodeClaim, error) {
	c, err := scanNodeClaim(db.QueryRow(`SELECT `+claimSelect+`
		FROM style_node_claims WHERE id=?`, id))
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// GetClaimByNode returns a claim by its (style_id, core_node_name) pair.
func GetClaimByNode(db *sql.DB, styleID int64, coreNodeName string) (*NodeClaim, error) {
	c, err := scanNodeClaim(db.QueryRow(`SELECT `+claimSelect+`
		FROM style_node_claims WHERE style_id=? AND core_node_name=? AND`+liveClaims, styleID, coreNodeName))
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// ClaimsByNodeForStyles is GetClaimByNode for a set of styles in one query,
// keyed [style_id][core_node_name], for the per-node walkers (store
// NodeClaimSet). The map stands in for the point read because
// style_node_claims carries UNIQUE(style_id, core_node_name): relax it and the
// two disagree silently. Same liveClaims predicate, so a retired claim is
// absent in both, and a style with no live claims is missing from the outer
// map, which reads as GetClaimByNode's sql.ErrNoRows.
func ClaimsByNodeForStyles(db DBTX, styleIDs []int64) (map[int64]map[string]*NodeClaim, error) {
	out := map[int64]map[string]*NodeClaim{}
	if len(styleIDs) == 0 {
		return out, nil
	}
	seen := make(map[int64]bool, len(styleIDs))
	args := make([]any, 0, len(styleIDs))
	var placeholders strings.Builder
	for _, id := range styleIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		if placeholders.Len() > 0 {
			placeholders.WriteByte(',')
		}
		placeholders.WriteByte('?')
		args = append(args, id)
	}
	rows, err := db.Query(`SELECT `+claimSelect+`
		FROM style_node_claims WHERE style_id IN (`+placeholders.String()+`) AND`+liveClaims, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		c, err := scanNodeClaim(rows)
		if err != nil {
			return nil, err
		}
		claim := c
		byNode := out[claim.StyleID]
		if byNode == nil {
			byNode = map[string]*NodeClaim{}
			out[claim.StyleID] = byNode
		}
		byNode[claim.CoreNodeName] = &claim
	}
	return out, rows.Err()
}

// IsPairedOnDeckNode reports whether coreNodeName is the paired (on-deck, back)
// position of a live claim on a live style of the process: a
// two_robot_press_index PairedCoreNode, which holds an empty carrier waiting to
// be indexed onto the front, so a part-number stamp there is refused. A blank
// name does not match (blank paired fields on other modes). A retired style or
// claim does not mark a node, or it would go on refusing stamps on a node the
// process has moved on from.
// PIN: TestIsPairedOnDeckNode
// PIN: TestLoadBin_RejectsStampOnPairedNode
func IsPairedOnDeckNode(db *sql.DB, processID int64, coreNodeName string) (bool, error) {
	name := strings.TrimSpace(coreNodeName)
	if name == "" {
		return false, nil
	}
	var exists int
	err := db.QueryRow(`
		SELECT EXISTS(
			SELECT 1 FROM style_node_claims c
			JOIN styles s ON c.style_id = s.id
			WHERE s.process_id = ?
			  AND s.deleted_at IS NULL
			  AND c.retired_at IS NULL
			  AND c.paired_core_node = ?
		)`, processID, name).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists == 1, nil
}

// UpsertClaim inserts or updates a claim and returns the row id. It refuses a
// swap mode outside protocol.ConfigurableSwapModes and a mode's missing or
// stray fields (modeArmViolation, noStaging), and stores no paired position on
// a mode that names none (domain.NodeClaimInput.SavedPair). kinds is Core's
// node list as the engine holds it (refuseNodes, whatever door the write came
// through); a caller with no node list passes the zero value, which refuses
// nothing. The dedicated-spot check is a property of the whole table, so it is
// not run here: a door that writes one claim uses UpsertClaimChecked, and the
// composer runs CheckKeepStagedSpots after its last write.
func UpsertClaim(db DBTX, kinds domain.CoreNodeKinds, in NodeClaimInput) (int64, error) {
	id, _, err := upsertClaim(db, kinds, in)
	return id, err
}

// UpsertClaimChecked is UpsertClaim followed by the dedicated-spot check, for
// a transaction that writes this one claim and nothing else.
func UpsertClaimChecked(tx DBTX, kinds domain.CoreNodeKinds, in NodeClaimInput) (int64, []KeptSpot, error) {
	id, prior, err := upsertClaim(tx, kinds, in)
	if err != nil {
		return 0, nil, err
	}
	var before []KeptSpot
	if prior != nil {
		before = append(before, *prior)
	}
	moved, err := CheckKeepStagedSpots(tx, before)
	return id, moved, err
}

// refuseNodes is the claim's refusals on Core's node list: a leg the list
// refuses (domain.CoreNodeKinds.RefuseLegs) and a position another station
// claims (refuseClaimedElsewhere). A claim that already names one is refused
// on its next write of any kind until it is fixed, but for the exemption
// refuseClaimedElsewhere makes.
func refuseNodes(db DBTX, kinds domain.CoreNodeKinds, in NodeClaimInput) error {
	if err := kinds.RefuseLegs(in); err != nil {
		return err
	}
	return refuseClaimedElsewhere(db, kinds, in)
}

// refuseClaimedElsewhere refuses a claim whose own or paired position Core's
// list marks as another station's (domain.CoreNodeKinds.ClaimedElsewhere),
// unless a live claim of a live style on this Edge already names the node as
// either: a double claim made before the rule, by an admin or by a direct edit
// stays editable (Core flags it on its Edges page), every save of its flow
// re-writing it, and another style of this Edge may name the node. One
// statement for a node Core marks, none otherwise.
// PIN: TestUpsertClaim_ANodeAnotherStationClaims.
func refuseClaimedElsewhere(db DBTX, kinds domain.CoreNodeKinds, in NodeClaimInput) error {
	for _, node := range []string{in.CoreNodeName, in.PairedCoreNode} {
		holder := kinds.ClaimedElsewhere(node)
		if holder == "" {
			continue
		}
		var held bool
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM style_node_claims c
			JOIN styles s ON s.id = c.style_id
			WHERE s.deleted_at IS NULL AND c.retired_at IS NULL
			  AND (c.core_node_name = ? OR c.paired_core_node = ?))`, node, node).Scan(&held); err != nil {
			return err
		}
		if !held {
			return &domain.ClaimedElsewhereError{Node: node, Holder: holder}
		}
	}
	return nil
}

// upsertClaim is UpsertClaim, also returning the spot the row kept before
// this write when it was a keep-staged claim (nil otherwise), read by the
// same statement that finds the row: the check needs it to see a spot move.
func upsertClaim(db DBTX, kinds domain.CoreNodeKinds, in NodeClaimInput) (int64, *KeptSpot, error) {
	// Trimmed here so no caller can bypass it.
	// Internal write path; silent trim, no warning log.
	in.CoreNodeName = strings.TrimSpace(in.CoreNodeName)
	in.PairedCoreNode = strings.TrimSpace(in.PairedCoreNode)
	in.ContainmentDestination = strings.TrimSpace(in.ContainmentDestination)
	in.PartialDestination = strings.TrimSpace(in.PartialDestination)

	if in.Role != protocol.ClaimRoleProduce {
		in.Role = protocol.ClaimRoleConsume
	}
	// swap_mode is required, a blank refused rather than defaulted: no mode is
	// a safe default (each needs its own stagings), so a default would trade a
	// mode error for a more misleading staging error.
	if in.SwapMode == "" {
		return 0, nil, fmt.Errorf("%w: swap_mode is required", protocol.ErrInvalidSwapMode)
	}
	// The modes a write may store (protocol.ConfigurableSwapModes). Not
	// "simple" (legacy rows only), not manual_swap (a loader is Core-owned,
	// served by Loader.SynthClaim, so a stored one is a second authority), not
	// the in-memory "press_position" marker. The composer's picker is checked
	// against it apart. PIN: TestComposerModesMatchProtocol
	if !slices.Contains(protocol.ConfigurableSwapModes(), in.SwapMode) {
		return 0, nil, fmt.Errorf("%w: %q is not a configurable swap_mode", protocol.ErrInvalidSwapMode, in.SwapMode)
	}
	// Unreachable (the allowlist refuses manual_swap): an assert of what a
	// loader claim must look like. An outbound destination, or the post-swap
	// bin has nowhere to go; auto-confirm, the operator's action at the window
	// being the acknowledgement.
	if in.IsLoaderNode() {
		if in.OutboundDestination == "" {
			return 0, nil, fmt.Errorf("manual_swap claims require outbound_destination to be set")
		}
		in.AutoConfirm = true
	}
	// Attribution: an empty Source is an internal caller with nothing to say
	// and reads as admin, the same answer a legacy row gives. Anything else
	// must be one of the four writers.
	if in.Source == "" {
		in.Source = domain.ClaimSourceAdmin
	}
	if !domain.IsClaimSource(in.Source) {
		return 0, nil, fmt.Errorf("claim source must be admin, hmi, generated or cloned, got %q", in.Source)
	}
	// The per-mode arms, one refusal, naming one field — see modeArmViolation.
	if err := modeArmViolation(in); err != nil {
		return 0, nil, err
	}
	// A paired position on a mode that names none is not stored
	// (domain.NodeClaimInput.SavedPair). After the arms, so a strict mode's
	// refusal of the field is still the answer a single_robot claim gets.
	in.PairedCoreNode = in.SavedPair()
	// Core's node list, asked of the input before any write (refuseNodes).
	if err := refuseNodes(db, kinds, in); err != nil {
		return 0, nil, err
	}

	var existingID int64
	var priorSpot, priorMarks, priorCarryover string
	var priorMode protocol.SwapMode
	err := db.QueryRow(`SELECT id, keep_staged_node, swap_mode, COALESCE(changeover_evac_nodes, ''),
		COALESCE(changeover_carryover_disposition, '') FROM style_node_claims WHERE style_id=? AND core_node_name=?`,
		in.StyleID, in.CoreNodeName).Scan(&existingID, &priorSpot, &priorMode, &priorMarks, &priorCarryover)
	if nerr := noStaging(kinds, &in, err == nil, priorSpot, priorMarks); nerr != nil {
		return 0, nil, nerr
	}
	if err == nil {
		// An absent carry-over leaves a stored one in place (updateClaim), so an
		// update blanking the outbound staging under a stored Out and back would
		// leave no "Out and back to", which modeArmViolation cannot see.
		// PIN: TestUpsertClaim_AnUpdateCannotLeaveOutAndBackWithNowhereToGo
		if in.ChangeoverCarryoverDisposition == nil && in.OutboundStaging == "" &&
			domain.CarryoverDisposition(priorCarryover) == domain.CarryoverOutboundStaging {
			return 0, nil, fmt.Errorf("changeover_carryover_disposition: %s keeps Out and back with no \"Out and back to\": pick the outbound staging the bin steps out to, or another carry-over",
				in.CoreNodeName)
		}
		// An absent name leaves a stored one in place, so a mode change that
		// says nothing about keep_staged_node would carry a spare into a mode
		// that refuses one. The input check above cannot see the stored name. A
		// save that keeps the mode is left alone: absent means untouched.
		if priorSpot != "" && in.KeepStagedNode == nil && priorMode != in.SwapMode &&
			flowspec.Steady(in.Role, in.SwapMode)[flowspec.KeepStagedNode] == flowspec.Forbidden {
			return 0, nil, fmt.Errorf("keep_staged_node: %s keeps a spare at %s; clear keep_staged_node before changing it to %s",
				in.CoreNodeName, priorSpot, in.SwapMode)
		}
		var prior *KeptSpot
		if priorSpot != "" {
			prior = &KeptSpot{StyleID: in.StyleID, Line: in.CoreNodeName, Spot: priorSpot}
		}
		return existingID, prior, updateClaim(db, existingID, in)
	}

	// INSERT takes the documented defaults for the absent-means-untouched
	// columns: a claim has to have a board position, a provenance and two
	// flag values from the moment it exists. Only UPDATE can leave a column
	// alone, because only UPDATE has a prior value to leave.
	sequence := 0
	if in.Sequence != nil {
		sequence = *in.Sequence
	}
	if sequence <= 0 {
		var maxSeq int
		db.QueryRow(`SELECT COALESCE(MAX(sequence), 0) FROM style_node_claims WHERE style_id=?`, in.StyleID).Scan(&maxSeq)
		sequence = maxSeq + 1
	}
	autoReorder := in.AutoReorder != nil && *in.AutoReorder
	refillBy := protocol.RefillByClearingRobot
	if in.RefillBy != nil {
		refillBy = in.RefillBy.OrDefault()
	}
	keepStagedNode := domain.OptValue(in.KeepStagedNode)
	allowedJSON := marshalAllowedPayloads(in.AllowedPayloadCodes)
	// INSERT OR IGNORE: if a concurrent writer inserted the same
	// (style_id, core_node_name) between our SELECT above and this
	// INSERT, RowsAffected==0 and we fall through to UPDATE the
	// winner's row with our values. Plain INSERT failed here with
	// UNIQUE constraint on the same race.
	res, err := db.Exec(`INSERT OR IGNORE INTO style_node_claims (style_id, core_node_name, role, swap_mode, payload_code,
		reorder_point, auto_reorder, inbound_staging, outbound_staging,
		inbound_source, outbound_destination, containment_destination, partial_destination, curtain_required, strict_pack, pack_tolerance_pct, hold_limit, allowed_payload_codes,
		keep_staged_node, paired_core_node, auto_confirm, sequence,
		lineside_soft_threshold, reuse_compatible_bins, auto_push,
		changeover_evac_nodes,
		refill_by, key_route, key_task, changeover_carryover_disposition, changeover_paired_staging,
		source, called_by, updated_at, source_preset_id, source_preset_version)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, datetime('now'), ?, ?)`,
		in.StyleID, in.CoreNodeName, in.Role, in.SwapMode, in.PayloadCode,
		in.ReorderPoint, autoReorder, in.InboundStaging, in.OutboundStaging,
		in.InboundSource, in.OutboundDestination, in.ContainmentDestination, in.PartialDestination, in.CurtainRequired, in.StrictPack, in.PackTolerancePct, in.HoldLimit, allowedJSON,
		keepStagedNode, in.PairedCoreNode, in.AutoConfirm, sequence,
		in.LinesideSoftThreshold, in.ReuseCompatibleBins, in.AutoPush,
		marshalEvacNodes(domain.OptValue(in.ChangeoverEvacNodes)),
		refillBy, marshalKeyRoute(domain.OptValue(in.KeyRoute)),
		domain.OptValue(in.KeyTask), carryoverOrDefault(in.ChangeoverCarryoverDisposition),
		domain.OptValue(in.ChangeoverPairedStaging),
		in.Source, in.CalledBy, in.SourcePresetID, in.SourcePresetVersion)
	if err != nil {
		return 0, nil, err
	}
	if affected, _ := res.RowsAffected(); affected == 1 {
		id, err := res.LastInsertId()
		return id, nil, err
	}
	if err := db.QueryRow(`SELECT id FROM style_node_claims WHERE style_id=? AND core_node_name=?`,
		in.StyleID, in.CoreNodeName).Scan(&existingID); err != nil {
		return 0, nil, err
	}
	return existingID, nil, updateClaim(db, existingID, in)
}

// noStaging is the save's No-staging rules. On a 2‑Robot Swap a staging equal
// to the source is stored blank (NodeClaimInput.SavedStaging), and blank is
// refused where the supply would have nowhere to wait
// (CoreNodeKinds.NoStagingRefusal). On a 1‑Robot Swap: both stagings or
// neither, No staging with a source and no kept spot
// (domain.SingleRobotStagingRefusal), the API's rule. Each reads the
// keep-staged spot and the tool-change marks as the row will hold them: an
// absent field leaves the stored one in place (stored says a row exists).
func noStaging(kinds domain.CoreNodeKinds, in *NodeClaimInput, stored bool, priorSpot, priorMarks string) error {
	spot, marked := domain.OptValue(in.KeepStagedNode), len(domain.OptValue(in.ChangeoverEvacNodes)) > 0
	if stored && in.KeepStagedNode == nil {
		spot = priorSpot
	}
	if stored && in.ChangeoverEvacNodes == nil {
		marked = priorMarks != "" && priorMarks != "[]"
	}
	in.InboundStaging = in.SavedStaging(spot, marked)
	if msg := kinds.NoStagingRefusal(*in, spot, marked); msg != "" {
		return fmt.Errorf("inbound_staging: %s", msg)
	}
	if field, msg := domain.SingleRobotStagingRefusal(*in, spot); msg != "" {
		return fmt.Errorf("%s: %s", field, msg)
	}
	// The spot as it will be stored, the stored one when the write says
	// nothing of it: keep staged is a switch on the inbound staging
	// (claimrules.KeptSpotRefused, as the API refuses it).
	if claimrules.KeptSpotRefused(spot, in.InboundStaging) {
		return fmt.Errorf("keep_staged_node: %s", domain.KeptSpotMessage)
	}
	return nil
}

// modeArmViolation is the per-mode arm of UpsertClaim: the fields a swap mode
// needs present or absent before a row may be written, the first violation
// named. Every mode is asked for its routing (domain.RefuseBlankRouting), a
// keep-staged spot, who brings the next carrier and an Out and back with
// nowhere to step out to; the strict modes for the rest of their row
// (domain.SteadyViolations). What needs the stored row is noStaging's. Each
// arm is the API's refusal (domain.ValidateNodeClaim) asked again, so an
// import meets it too.
func modeArmViolation(in NodeClaimInput) error {
	if err := domain.RefuseBlankRouting(in); err != nil {
		return err
	}
	// A keep-staged node in a mode whose row forbids it: no swap of that mode
	// fetches from the spot.
	if domain.ClaimInputHas(in, flowspec.KeepStagedNode) &&
		flowspec.Steady(in.Role, in.SwapMode)[flowspec.KeepStagedNode] == flowspec.Forbidden {
		return fmt.Errorf("keep_staged_node: %s", domain.KeepStagedModesMessage)
	}
	// The strict modes (domain.StrictSteadyModes) take their whole row from
	// flowspec.Steady: every Required field refused blank, every Forbidden one
	// refused populated, so an import cannot store a claim the planner would
	// refuse after START. The first violation, in the row's order, is the error.
	if violations := domain.SteadyViolations(in); len(violations) > 0 {
		v := violations[0]
		if v.Need == flowspec.Required {
			return fmt.Errorf("%s claims require %s to be set", in.SwapMode, v.Field)
		}
		return fmt.Errorf("%s claims do not use %s; clear it", in.SwapMode, v.Field)
	}
	// Who brings the next carrier names a robot, or nothing (the clearing
	// robot); another value would show the operator robot 0
	// (protocol.RefillBy.RobotNumber). shared/saverules/golden.json's
	// refill_by_names_no_robot rows.
	if in.RefillBy != nil && !in.RefillBy.OrDefault().Valid() {
		return fmt.Errorf("refill_by %q is not a robot that brings the next carrier (want one of %v)",
			*in.RefillBy, protocol.RefillBys())
	}
	// Robot 2 or Robot 3 bringing the next carrier is the Index Swap's
	// choreography: every other row forbids it (a strict mode refused it
	// above). The golden's refill_by_index_robot rows.
	if domain.ClaimInputHas(in, flowspec.RefillBy) &&
		flowspec.Steady(in.Role, in.SwapMode)[flowspec.RefillBy] == flowspec.Forbidden {
		return fmt.Errorf("%s claims do not use refill_by: Robot 2 or Robot 3 bringing the next carrier is %s's",
			in.SwapMode, protocol.SwapModeTwoRobotPressIndex)
	}
	// One node for both of a 1-Robot Swap's stagings (domain.StagingsCollide).
	if msg := domain.StagingsCollide(in); msg != "" {
		return fmt.Errorf("%s: %s", flowspec.OutboundStaging, msg)
	}
	// A blank "Out and back to": the carry-over walks the bin to the claim's
	// outbound staging, and with none the plan falls back to Fresh bin and
	// nobody is told. The golden's out_and_back_blank rows.
	if domain.OptValue(in.ChangeoverCarryoverDisposition) == domain.CarryoverOutboundStaging && in.OutboundStaging == "" {
		return fmt.Errorf("changeover_carryover_disposition: Out and back has no \"Out and back to\": pick the outbound staging the bin steps out to")
	}
	return nil
}

// updateClaim writes the columns the caller expressed an opinion about: the
// always-written set, and of the pointer-typed columns (NodeClaimInput's
// absent-means-untouched contract) only those the caller set, so a writer
// sending a subset leaves the rest as stored.
// PIN: TestUpsertStyleNodeClaim_EditorSaveIsANoOp
// PIN: TestUpsertStyleNodeClaim_EvacFieldsAreEditable
func updateClaim(db DBTX, id int64, in NodeClaimInput) error {
	allowedJSON := marshalAllowedPayloads(in.AllowedPayloadCodes)

	// Attribution is always written: the row says who LAST wrote it, and
	// updated_at is when. retired_at is cleared — an upsert onto a retired
	// (style, node) is the same claim coming back, under the same id, so the
	// history that points at it keeps pointing at a real row.
	sets := []string{
		`role=?`, `swap_mode=?`, `payload_code=?`, `reorder_point=?`,
		`inbound_staging=?`, `outbound_staging=?`, `inbound_source=?`, `outbound_destination=?`,
		`containment_destination=?`, `partial_destination=?`, `curtain_required=?`, `strict_pack=?`, `pack_tolerance_pct=?`, `hold_limit=?`,
		`allowed_payload_codes=?`,
		`paired_core_node=?`, `auto_confirm=?`, `lineside_soft_threshold=?`,
		`reuse_compatible_bins=?`, `auto_push=?`,
		`source=?`, `called_by=?`, `updated_at=datetime('now')`, `retired_at=NULL`,
	}
	args := []any{
		in.Role, in.SwapMode, in.PayloadCode, in.ReorderPoint,
		in.InboundStaging, in.OutboundStaging, in.InboundSource, in.OutboundDestination,
		in.ContainmentDestination, in.PartialDestination, in.CurtainRequired, in.StrictPack, in.PackTolerancePct, in.HoldLimit,
		allowedJSON,
		in.PairedCoreNode, in.AutoConfirm, in.LinesideSoftThreshold,
		in.ReuseCompatibleBins, in.AutoPush,
		in.Source, in.CalledBy,
	}
	if in.SourcePresetID != nil {
		sets, args = append(sets, `source_preset_id=?`), append(args, *in.SourcePresetID)
	}
	if in.SourcePresetVersion != nil {
		sets, args = append(sets, `source_preset_version=?`), append(args, *in.SourcePresetVersion)
	}

	if in.AutoReorder != nil {
		sets, args = append(sets, `auto_reorder=?`), append(args, *in.AutoReorder)
	}
	if in.KeepStagedNode != nil {
		sets, args = append(sets, `keep_staged_node=?`), append(args, *in.KeepStagedNode)
	}
	if in.Sequence != nil {
		sets, args = append(sets, `sequence=?`), append(args, *in.Sequence)
	}
	if in.RefillBy != nil {
		sets, args = append(sets, `refill_by=?`), append(args, in.RefillBy.OrDefault())
	}
	if in.ChangeoverEvacNodes != nil {
		sets, args = append(sets, `changeover_evac_nodes=?`), append(args, marshalEvacNodes(*in.ChangeoverEvacNodes))
	}
	if in.ChangeoverCarryoverDisposition != nil {
		sets, args = append(sets, `changeover_carryover_disposition=?`), append(args, string(*in.ChangeoverCarryoverDisposition))
	}
	if in.ChangeoverPairedStaging != nil {
		sets, args = append(sets, `changeover_paired_staging=?`), append(args, *in.ChangeoverPairedStaging)
	}
	if in.KeyRoute != nil {
		sets, args = append(sets, `key_route=?`), append(args, marshalKeyRoute(*in.KeyRoute))
	}
	if in.KeyTask != nil {
		sets, args = append(sets, `key_task=?`), append(args, *in.KeyTask)
	}

	args = append(args, id)
	_, err := db.Exec(`UPDATE style_node_claims SET `+strings.Join(sets, ", ")+` WHERE id=?`, args...)
	return err
}

// marshalKeyRoute stores the ordered via-point list. Order is meaningful to
// SEER, so it is a JSON array, the encoding of the allowed-payload and
// evac-position lists: one TEXT column, no join table, never queried by
// element.
func marshalKeyRoute(points []string) string {
	return marshalAllowedPayloads(points)
}

// marshalEvacNodes stores the per-position tooling-relevance set as
// allowed_payload_codes is stored: a JSON array, and the empty string for an
// empty set rather than "[]", so "no position marked" reads the same on a row
// written today and one that predates the column.
func marshalEvacNodes(positions []string) string {
	return marshalAllowedPayloads(positions)
}

func marshalAllowedPayloads(codes []string) string {
	if len(codes) == 0 {
		return ""
	}
	data, _ := json.Marshal(codes)
	return string(data)
}

// DeleteClaim removes a claim row by id — unless changeover history still
// points at it, in which case the row is RETIRED instead.
//
// changeover_node_tasks.from_claim_id / to_claim_id are how a past
// changeover's "from part X to part Y" label resolves. Edge runs with foreign
// keys off, so a hard DELETE would leave those pointers dangling and the label
// blank. A retired row keeps the label readable; every list read skips it
// (liveClaims), and re-adding the same (style, node) claim revives it under
// the same id.
func DeleteClaim(db DBTX, id int64) error {
	_, err := deleteClaim(db, id)
	return err
}

// DeleteClaimChecked is DeleteClaim for a transaction that removes this one
// claim. Removing a row cannot make two claims share a spot, so the check runs
// only when the row kept one: clearing a spot is refused while orders still
// deliver to it.
func DeleteClaimChecked(tx DBTX, id int64) ([]KeptSpot, error) {
	prior, err := deleteClaim(tx, id)
	if err != nil || prior == nil {
		return nil, err
	}
	return CheckKeepStagedSpots(tx, []KeptSpot{*prior})
}

// deleteClaim is DeleteClaim, returning the spot the row kept when it was a
// keep-staged claim. The DELETE / retire returns the old values itself, so a
// delete costs no extra read to know whether it cleared a spot.
func deleteClaim(db DBTX, id int64) (*KeptSpot, error) {
	// Every door's floor: a running style's position holding a bin is not
	// removed (refuseStrandingARunningBin); the composer's stricter guard sees
	// the whole flow.
	// PIN: TestDeleteClaim_RefusesToStrandARunningBin
	// PIN: TestDeleteClaim_AllowsAStyleNobodyIsRunning
	if err := refuseStrandingARunningBin(db, id); err != nil {
		return nil, err
	}
	var refs int
	if err := db.QueryRow(`SELECT COUNT(*) FROM changeover_node_tasks
		WHERE from_claim_id = ?1 OR to_claim_id = ?1`, id).Scan(&refs); err != nil {
		return nil, fmt.Errorf("claim %d: count history references: %w", id, err)
	}
	const returning = ` RETURNING style_id, core_node_name, keep_staged_node`
	stmt := `DELETE FROM style_node_claims WHERE id=?` + returning
	if refs > 0 {
		stmt = `UPDATE style_node_claims
			SET retired_at = datetime('now'), updated_at = datetime('now')
			WHERE id = ? AND retired_at IS NULL` + returning
	}
	var prior KeptSpot
	err := db.QueryRow(stmt, id).Scan(&prior.StyleID, &prior.Line, &prior.Spot)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // no live row by that id: nothing removed, as before
	}
	if err != nil || prior.Spot == "" {
		return nil, err
	}
	return &prior, nil
}

// refuseStrandingARunningBin refuses deleting a claim whose position is on the
// style its process is running and holds a carrier: the level sweep, the PLC
// tick and the delivered handlers all resolve by (active_style_id,
// core_node_name), so that carrier would be stranded. It is gated on the bin,
// not on the style running, so setting up a running process's positions with
// no bin on them is allowed. One statement on the delete path.
func refuseStrandingARunningBin(db DBTX, id int64) error {
	var node string
	err := db.QueryRow(`
		SELECT c.core_node_name
		FROM style_node_claims c
		JOIN processes p ON p.active_style_id = c.style_id
		JOIN process_nodes pn ON pn.process_id = p.id
		     AND pn.core_node_name = c.core_node_name AND pn.deleted_at IS NULL
		JOIN process_node_runtime_states r ON r.process_node_id = pn.id
		WHERE c.id = ? AND c.retired_at IS NULL AND r.active_bin_id IS NOT NULL`, id).Scan(&node)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil // not running, or nothing standing on it
	case err != nil:
		return fmt.Errorf("claim %d: running-bin check: %w", id, err)
	}
	return fmt.Errorf("%w: %s holds a bin on the style this process is running. Move the bin in Core first (Bins → Move), then change the position here.",
		domain.ErrRunningPositionMove, node)
}

// carryoverOrDefault writes 'replace' when the caller said nothing, matching
// the column default. The zero value of the type is the empty string, and an
// empty string in this column would read as "unset" to anything that checks it
// literally rather than through domain.CarryoverFor.
func carryoverOrDefault(d *domain.CarryoverDisposition) string {
	if d == nil || *d == "" {
		return string(domain.CarryoverReplace)
	}
	return string(*d)
}

// StampClaimPresetProvenance writes source_preset_id and source_preset_version
// on the live claims of one style (a retired row's provenance is history) and
// nothing else. Not through updateClaim, whose always-written columns would
// make the caller reproduce the flow exactly or rewrite it. Not updated_at
// either: flowProvenance (service/station_composer.go) turns it into the
// set-up card's "Flow saved ... from the desktop", and naming a preset stamps
// every style of that shape, so moving it would tell an operator an engineer
// changed a flow nobody touched.
// PIN: TestPresets_NamingACandidateStampsExactlyItsMembers
func StampClaimPresetProvenance(db *sql.DB, styleID, presetID int64, version int) (int64, error) {
	res, err := db.Exec(`UPDATE style_node_claims
		SET source_preset_id = ?, source_preset_version = ?
		WHERE style_id = ? AND retired_at IS NULL`, presetID, version, styleID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ServedClaim is a live claim of a process's running or incoming style, with
// the process and the style it belongs to: one input row of the station
// view's served pass.
type ServedClaim struct {
	Claim       NodeClaim
	ProcessID   int64
	ProcessName string
	// StyleName is what Core's sourcing verdict is keyed by, with the process
	// name.
	StyleName string
	// Incoming is true for the process's target style when it is not the
	// running one.
	Incoming bool
}

// ListServedClaims returns the live claims of every process's running style
// and of its incoming style (a target that is not the running one), in ONE
// query: per process in name order, the running style's claims then the
// incoming style's, each in (sequence, core_node_name) order, the order
// ListClaims gives. A retired style or claim reads as absent, as in
// ListClaims. Every claim is returned, loader claims included: which of them
// a board serves is the caller's question (service isLoaderClaim).
//
// The styles are a derived table whose columns name none of the claim's, so
// claimSelect and scanNodeClaim are reused verbatim.
func ListServedClaims(db *sql.DB) ([]ServedClaim, error) {
	rows, err := db.Query(`SELECT ` + claimSelect + `, x.pid, x.pname, x.sname, x.incoming
		FROM style_node_claims
		JOIN (
			SELECT p.id AS pid, p.name AS pname, s.id AS sid, s.name AS sname, 0 AS incoming
			FROM processes p JOIN styles s ON s.id = p.active_style_id AND s.deleted_at IS NULL
			UNION ALL
			SELECT p.id, p.name, s.id, s.name, 1
			FROM processes p JOIN styles s ON s.id = p.target_style_id AND s.deleted_at IS NULL
			WHERE p.active_style_id IS NULL OR p.target_style_id != p.active_style_id
		) x ON x.sid = style_node_claims.style_id
		WHERE` + liveClaims + `
		ORDER BY x.pname, x.pid, x.incoming, style_node_claims.sequence, style_node_claims.core_node_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ServedClaim
	for rows.Next() {
		var sc ServedClaim
		c, err := scanNodeClaim(servedScanner{rows, &sc})
		if err != nil {
			return nil, err
		}
		sc.Claim = c
		out = append(out, sc)
	}
	return out, rows.Err()
}

// servedScanner scans a claim row's own columns into scanNodeClaim's
// destinations and the derived table's into the ServedClaim.
type servedScanner struct {
	rows *sql.Rows
	sc   *ServedClaim
}

func (s servedScanner) Scan(dest ...any) error {
	return s.rows.Scan(append(dest, &s.sc.ProcessID, &s.sc.ProcessName, &s.sc.StyleName, &s.sc.Incoming)...)
}

// Each place a claim names, by its column: claimPlacesSQL's kind.
const (
	placeOwn             = "own"
	placePaired          = "paired"
	placeOutboundDest    = "outbound_destination"
	placeKeepStaged      = "keep_staged"
	placeInboundStaging  = "inbound_staging"
	placeOutboundStaging = "outbound_staging"
)

// claimPlacesSQL is every place a live claim of a live style names, one row per
// claim and column, as (process_id, place, kind, pair_mode): the one derivation
// the bins watch list (ListClaimWatchPlaces) and the seat set (SeatWork) both
// read, each through its own kinds, so the two lists cannot drift. kind is the
// column (the place* constants); pair_mode is the claim's swap mode on a row
// that names a pair (the claim's own node when it has a paired_core_node, and
// the paired node), else blank.
const claimPlacesSQL = `
		SELECT s.process_id, c.core_node_name AS place, '` + placeOwn + `' AS kind,
			CASE WHEN c.paired_core_node <> '' THEN c.swap_mode ELSE '' END AS pair_mode
		FROM style_node_claims c
		JOIN styles s ON s.id = c.style_id
		WHERE s.deleted_at IS NULL AND` + liveClaims + `
		AND c.core_node_name <> ''
		UNION ALL
		SELECT s.process_id, c.paired_core_node, '` + placePaired + `', c.swap_mode
		FROM style_node_claims c
		JOIN styles s ON s.id = c.style_id
		WHERE s.deleted_at IS NULL AND` + liveClaims + `
		AND c.paired_core_node <> ''
		UNION ALL
		SELECT s.process_id, c.outbound_destination, '` + placeOutboundDest + `', ''
		FROM style_node_claims c
		JOIN styles s ON s.id = c.style_id
		WHERE s.deleted_at IS NULL AND` + liveClaims + `
		AND c.role = 'produce' AND c.outbound_destination <> ''
		UNION ALL
		SELECT s.process_id, c.keep_staged_node, '` + placeKeepStaged + `', ''
		FROM style_node_claims c
		JOIN styles s ON s.id = c.style_id
		WHERE s.deleted_at IS NULL AND` + liveClaims + `
		AND c.keep_staged_node <> ''
		UNION ALL
		SELECT s.process_id, c.inbound_staging, '` + placeInboundStaging + `', ''
		FROM style_node_claims c
		JOIN styles s ON s.id = c.style_id
		WHERE s.deleted_at IS NULL AND` + liveClaims + `
		AND c.inbound_staging <> ''
		UNION ALL
		SELECT s.process_id, c.outbound_staging, '` + placeOutboundStaging + `', ''
		FROM style_node_claims c
		JOIN styles s ON s.id = c.style_id
		WHERE s.deleted_at IS NULL AND` + liveClaims + `
		AND c.outbound_staging <> ''`

// seatKinds is the places that are seats (SeatWork): a claim's own node and
// its paired_core_node. The other places are watched, not seats.
const seatKinds = `('` + placeOwn + `', '` + placePaired + `')`

// ListClaimWatchPlaces returns, per process id, the distinct places its live
// claims name across every live style that an Edge decision reads from the
// bins table, sorted, in one statement: every style, so the watch list
// (StationService.heldBinNodes) does not move with a changeover. Its readers:
// a produce claim's outbound_destination (Engine.RecallContainedPayload);
// keep_staged_node (Engine.spotsCleared, keepSpot); the inbound and outbound
// staging (Engine.runningMoveOccupancy); paired_core_node (Engine.SendBack).
// Every kind of claimPlacesSQL but the claim's own node,
// which its seat's row puts on the list (a position or a SeatWork seat).
func ListClaimWatchPlaces(db DBTX) (map[int64][]string, error) {
	rows, err := db.Query(`SELECT DISTINCT process_id, place FROM (` + claimPlacesSQL + `)
		WHERE kind <> '` + placeOwn + `'
		ORDER BY process_id, place`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]string{}
	for rows.Next() {
		var processID int64
		var dest string
		if err := rows.Scan(&processID, &dest); err != nil {
			return nil, err
		}
		out[processID] = append(out[processID], dest)
	}
	return out, rows.Err()
}
