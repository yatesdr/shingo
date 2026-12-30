// Package bins holds bin-aggregate persistence for shingo-core: bin CRUD, bin
// types, manifests, node and bin-type bindings, and the SQL fragments the bin
// finders compose. The outer store/ keeps one-line delegate methods on
// *store.DB; methods whose return type or mutations span aggregates stay there
// as composition methods.
package bins

import (
	"database/sql"
	"errors"
	"fmt"
	"shingo/protocol"
	"shingo/protocol/clock"
	"strings"
	"time"

	"shingocore/domain"
	"shingocore/store/internal/helpers"
	"shingocore/store/internal/nodetree"
	"shingocore/store/loaders"
	"shingocore/store/reservations"
)

// Bin is the bin domain entity, domain.Bin under the name this package's reads,
// scans and writes use.
type Bin = domain.Bin

// HeightArm is the height a want admits, as a WHERE arm over the candidate b
// and its type bt: domain.Height.Admits in SQL, through the carrier state's one
// SQL spelling (helpers.CarrierStateSQL). None and a stack exclude tops &
// bottoms, Layers(0) admits every empty and adds nothing, TopsAndBottomsOnly
// admits tops & bottoms alone. Every empty finder appends it through emptyTail,
// and the level counts append it with their caller's height. It is not part of
// emptyCarrierWhere or EmptyOfTypeInGroupWhere: the heights census
// (store.DB.CountEmptyBinsOfTypeInGroupByTotes) shares those, and its 0 bucket
// is the tops & bottoms row's resident. Binds no argument.
// PIN: TestHeightArm_AgreesWithAdmits
func HeightArm(h domain.Height) string {
	state := helpers.CarrierStateSQL("b", "bt")
	switch {
	case h == protocol.TopsAndBottomsOnly:
		return `
	  AND ` + state + ` = '` + string(protocol.CarrierTopsAndBottoms) + `'`
	case h == protocol.Layers(0):
		return ""
	}
	return `
	  AND ` + noHeightSaidSQL()
}

// noHeightSaidSQL is what HeightArm admits for no height said: the candidate is
// not tops & bottoms. The keeper's residents (KanbanResidentsOfTypeSQL) and the
// loop read (store.DB.ListKanbanLoop, as a column) read it too.
func noHeightSaidSQL() string {
	return helpers.CarrierStateSQL("b", "bt") + ` <> '` + string(protocol.CarrierTopsAndBottoms) + `'`
}

// emptyTail is how every empty finder ends: the height its want admits
// (HeightArm), then the ladder and the accessible order (preferredEmptyOrder).
// One function so no finder takes the order without the arm.
func emptyTail(a *emptyQueryArgs, want domain.Height) string {
	return emptyTailRanked(a, want, "")
}

// emptyTailRanked is emptyTail with a ranked find's term ahead of the order
// (EmptyFence.rankTerm, blank for a find that is not ranked).
func emptyTailRanked(a *emptyQueryArgs, want domain.Height, rank string) string {
	return HeightArm(want) + rankedEmptyOrder(a, want, rank)
}

// EmptyFinderFirst is which of the carts ids the empty finders take first for
// want, by their own tail (emptyTail: the height arm, the ladder, then the
// accessible order), asked of those carts alone and of nothing else the
// finders filter on, so a cart an order holds is ranked too. 0 when want
// admits none of them. Its reader is the re-aim of a waiting empty pull
// (dispatch's finderTakesFront).
// PIN: TestReaim_AnEmptyPullTakesTheFrontCartOnlyAtTheHeightTheFinderTakes (dispatch)
func EmptyFinderFirst(db *sql.DB, want domain.Height, ids ...int64) (int64, error) {
	a := &emptyQueryArgs{vals: []any{ids}}
	var id int64
	err := db.QueryRow(`SELECT b.id `+BinFromClause+`
	WHERE b.id = ANY($1::bigint[])`+emptyTail(a, want), a.vals...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// LabelsByPayloadCode returns the labels of the bins carrying a payload code,
// capped at limit (0 = no cap), and their total count: labels, because the
// operator has to go find them. Its reader is the guard on renaming or deleting
// a payload template (service.PayloadService.refuseIfBinsCarry, which says why
// bins.payload_code, having no foreign key, needs one).
func LabelsByPayloadCode(db *sql.DB, code string, limit int) ([]string, int, error) {
	var total int
	if err := db.QueryRow(`SELECT COUNT(*) FROM bins WHERE payload_code = $1`, code).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count bins for payload %q: %w", code, err)
	}
	if total == 0 {
		return nil, 0, nil
	}
	q := `SELECT label FROM bins WHERE payload_code = $1 ORDER BY label`
	args := []any{code}
	if limit > 0 {
		q += ` LIMIT $2`
		args = append(args, limit)
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, total, fmt.Errorf("list bins for payload %q: %w", code, err)
	}
	defer rows.Close()
	var labels []string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			return nil, total, err
		}
		labels = append(labels, l)
	}
	return labels, total, rows.Err()
}

// BinJoinQuery is the SELECT prefix of every bin-reading query, exported for the
// cross-aggregate readers in store/ that add their own WHERE; ScanBin reads its
// row. pending_reserved_by is reservations.BinSpokenForByOrderSQL, the holder of
// the bin's pending reservation: BinSpokenForSQL's row set, carried as a column
// for the Go readers that judge a scanned row (binresolver.BinUnavailableReasonFor
// and the pickers sharing it), whose question is owner-aware: an order may pick
// up the bin it reserved, and not one a stranger reserved. Pending is enough: a
// confirmed reservation moves with claimed_by, which is projected too.
// node_synthetic and node_disabled are domain.Bin's AtSyntheticNode and
// AtDisabledNode, each false for a bin at no node.
const BinJoinQuery = `SELECT b.id, b.bin_type_id, b.label, b.description, b.node_id, b.status, b.claimed_by, b.staged_at, b.staged_expires_at,
	COALESCE(b.payload_code, ''), b.manifest, b.uop_remaining, b.delta_epoch, b.manifest_confirmed,
	b.locked, b.locked_by, b.locked_at, b.last_counted_at, b.last_counted_by,
	b.loaded_at, b.anomaly_at, COALESCE(b.anomaly_note, ''), b.created_at, b.updated_at,
	bt.code, COALESCE(n.name, ''), COALESCE(p.uop_capacity, 0),
	bt.required_robot_group, bt.bare, bt.family_id, COALESCE(p.robot_group, ''),
	COALESCE(p.near_empty_enabled, false), COALESCE(p.near_empty_robot_group, ''),
	COALESCE(p.near_empty_threshold_pct, 0),
	` + reservations.BinSpokenForByOrderSQL + ` AS pending_reserved_by,
	COALESCE(b.quality_hold, false) AS quality_hold,
	COALESCE(n.is_synthetic, false) AS node_synthetic,
	NOT COALESCE(n.enabled, true) AS node_disabled,
	b.totes_on_cart, bt.totes_per_layer, b.held_since,
	` + helpers.LostByHandSQL + ` AS lost_by_hand
	` + BinFromClause

// BinFromClause is the FROM/JOIN half of every bin-reading query, split out of
// BinJoinQuery so a COUNT over the same population can reach it.
//
// A count that repeated these joins by hand would be a second definition of
// "which bins exist and what is a bin's type and node" — and the aliases b, bt,
// n, p are what every shared WHERE fragment in this file is written against, so
// a divergence would not be a compile error, it would be a different answer.
const BinFromClause = `FROM bins b
	JOIN bin_types bt ON bt.id = b.bin_type_id
	LEFT JOIN nodes n ON n.id = b.node_id
	LEFT JOIN payloads p ON p.code = b.payload_code`

// NotForeignDugArm hides a candidate standing in a lane a foreign dig holds: a
// live dig-mode mouth row on the candidate's lane (its node's parent, the join
// store.DB.ListChildNodesUnlocked makes from the other side) that
// reservations.DigExclusionSQL does not exempt for this asker. It hides that
// lane and nothing else, so a sibling lane of the group stays a candidate. It
// is what hides a carrier the dig has not claimed: without it a parked order
// re-picks the dug lane's buried empty every tick. It is find-side only: a count
// that hid a dug-lane resident would order a carrier nothing cancels.
// PIN: TestDigExclusion_TheDigRowAloneDivertsToTheFreeLane, TestDigExclusion_HidesTheDugLaneAndNothingElse
// PIN: TestEmptyOfTypeInGroup_TheyPartOnlyUnderAForeignDig
func NotForeignDugArm(modeParam, askerParam, laneOwnerParam int) string {
	return fmt.Sprintf(`
	  AND NOT EXISTS (
		SELECT 1 FROM reservations dig_hold
		 WHERE dig_hold.resource_kind = 'mouth'
		   AND dig_hold.node_id = n.parent_id
		   AND `+reservations.ActiveStateSQL("dig_hold.")+`
		   AND dig_hold.mode = $%d
		   AND %s
	  )`, modeParam, reservations.DigExclusionSQL("dig_hold.order_id", askerParam, laneOwnerParam))
}

// emptyQueryArgs accumulates bind values and hands out their positions. The
// empty finders compose optional arms (a zone, a fence, a dig exclusion), and an
// absent one shifts every placeholder after it; numbering by hand across a
// finder's two statements binds a value to the wrong clause, a query that runs
// and answers another question. add returns the 1-based position of the value
// it appended, which is what the arm renderers take.
type emptyQueryArgs struct{ vals []any }

func (a *emptyQueryArgs) add(v any) int {
	a.vals = append(a.vals, v)
	return len(a.vals)
}

// EmptyFence is what a plant-wide empty search knows about who is asking and on
// whose behalf. The zero EmptyFence fences nothing: every read with no order in
// hand gets it, and plant-wide sharing is its answer. An order's ask says so
// (Asking) and is an outsider at every strict kanban that does not support its
// process; a keeper's top-off (OriginGroup) is also kept out of the group it
// fills and of every kanban with supports. FencedNodesCTE renders the rules.
// PIN: TestFence_SharingIsTheDefault
type EmptyFence struct {
	// ProcessNode is the asker's process node NAME — the identity the supports
	// table is keyed on. Blank means "supported nowhere", which is the correct
	// reading for an ask that names no process: it is an outsider at every
	// strict group, which is the safe direction.
	ProcessNode string
	// OriginGroup is the kanban this ask exists to FILL, by name.
	// Blank for everything that is not a level keeper's top-off.
	OriginGroup string
	// Sources are the groups a keeper's ask may pull from, in rank order: its
	// kanban's sources, read with the episode. Non-empty limits the find to carts
	// under a source or above another kanban's pool (FencedNodesCTE) and ranks it
	// by source, ahead of AccessibleEmptyOrder; empty is the plant-wide predicate.
	// It rides a keeper's fence; the plant-wide finders and the keeper's forecast
	// (SourceableCounts) read it, and the group-scoped finders take no fence.
	Sources []int64
	// Asking says an order's ask is behind the find: the finder's fence sets it
	// (plan.Finder.emptyFenceFor), and a read with no order in hand leaves it
	// false. An ask that names no process is an outsider at every strict kanban,
	// as it is at a strict group it names (nodes.GroupFencesAsker). A keeper's
	// top-off is fenced by the group it fills already, so Asking changes nothing
	// it finds.
	// PIN: TestFence_TheKeepersTopOffIsUnchangedByTheAsk
	Asking bool
}

// Empty reports whether this fence excludes nothing, so a caller can skip
// rendering the CTE entirely rather than run a walk over an empty root set: a
// read with no order in hand. An ask (Asking) is not empty, a process named or
// not.
func (f EmptyFence) Empty() bool {
	return !f.Asking && f.ProcessNode == "" && f.OriginGroup == "" && len(f.Sources) == 0
}

// fenceArms renders the fence for one plant-wide find: the CTE that goes in front
// of the statement, the WHERE arms that read it, and the parameter that carries
// the sources (0 with none).
func (f EmptyFence) fenceArms(a *emptyQueryArgs) (cte, where string, sourcesParam int) {
	if f.Empty() {
		return "", "", 0
	}
	cte = FencedNodesCTE(a.add(f.ProcessNode), a.add(f.OriginGroup), a.add(protocol.EpisodeKindKanban))
	where = NotFencedArm()
	if len(f.Sources) > 0 {
		sourcesParam = a.add(f.Sources)
		cte += sourcedNodesCTE(sourcesParam)
		where += `
	  AND (b.node_id IN (SELECT id FROM sourced) OR ` + abovePoolCartSQL() + `)`
	}
	return cte, where, sourcesParam
}

// sourcedNodesCTE continues FencedNodesCTE's WITH with the sources' nodes, each
// source's own and its descendants', every one with the source it stands under: a
// source may hold its carriers in lanes.
func sourcedNodesCTE(sourcesParam int) string {
	return fmt.Sprintf(`, sourced(id, root) AS (
		SELECT id, id FROM nodes WHERE id = ANY($%d::bigint[])
		UNION ALL
		SELECT n3.id, s.root FROM nodes n3 JOIN sourced s ON n3.parent_id = s.id
	) `, sourcesParam)
}

// ranked reports whether this fence's find is one statement in its own order: a keeper's
// deficit ask, which takes another kanban's cart above its pool first, or a find with sources,
// which takes them by rank. A zone pass ahead of it would take a nearer cart over a ranked one,
// so where the zone still counts it is a term of the order (rankTerm).
func (f EmptyFence) ranked() bool { return f.OriginGroup != "" || len(f.Sources) > 0 }

// rankTerm is the sort key ahead of the plant's order for a ranked find, blank for any other:
// for a keeper's ask, another kanban's cart above its pool first (so a stranger goes home before
// a supermarket gives one), then the sources in rank order, or with none the asker's zone.
// sourcesParam is the parameter fenceArms named.
// PIN: TestKanbanSources_TheKeepersFind, TestKanbanPin_AStrangerGoesHomeWhateverTheFence
func (f EmptyFence) rankTerm(a *emptyQueryArgs, sourcesParam int, zone string) string {
	if !f.ranked() {
		return ""
	}
	var terms string
	if f.OriginGroup != "" {
		terms += abovePoolCartSQL() + ` DESC,
	         `
	}
	switch {
	case len(f.Sources) > 0:
		terms += fmt.Sprintf(`(SELECT MIN(array_position($%d::bigint[], so.root)) FROM sourced so WHERE so.id = b.node_id) ASC,
	         `, sourcesParam)
	case zone != "":
		terms += fmt.Sprintf(`(n.zone = $%d) IS NOT TRUE,
	         `, a.add(zone))
	}
	return terms
}

// Args returns the three bind values FencedNodesCTE's placeholders take, in the
// order the placeholders were named. Beside the renderer, on DigAsker.Args's
// precedent, so a caller cannot pass them in the wrong order or forget one.
func (f EmptyFence) Args() []any {
	return []any{f.ProcessNode, f.OriginGroup, protocol.EpisodeKindKanban}
}

// FencedNodesCTE renders the nodes an asker may not source an empty from, one
// descendant walk from the fenced roots (a group nested in one is fenced too):
// (i) each strict kanban that does not support the asker's process, so a keeper,
// naming none, is an outsider at every one; (ii) for a keeper's top-off, the
// group it fills, strict or not; (iii) for a keeper's top-off, each kanban with
// supports, so two lineside kanbans short at once do not trade carts. above_pool
// counts each other kanban's carts past its pool by the loop read's rule
// (KanbanLoopCTEs, flights included); such a cart on that kanban's own slot is
// owned by nobody and passes every rule (NotFencedArm). The parameters carry the
// asker's process, the origin group and the kanban episode kind.
// PIN: TestFence_StrictGroupHidesFromOutsidersAndNotFromSupported, TestFence_StrictWithNoSupportsFencesEveryone
// PIN: TestFence_KeeperNeverSourcesFromTheGroupItIsFilling, TestKanbanSources_NoLinesideRaid, TestFence_ClosesNesting
// PIN: TestKanbanPin_AStrangerGoesHomeWhateverTheFence, TestKanbanPin_R6WithKsCartsOnRobots
func FencedNodesCTE(processParam, originParam, kindParam int) string {
	return fmt.Sprintf(`WITH RECURSIVE fenced_roots(id) AS (
		SELECT k.node_id FROM kanbans k
		 WHERE %[1]s
		UNION
		SELECT g.id FROM nodes g WHERE $%[2]d <> '' AND g.name = $%[2]d
		UNION
		SELECT s.kanban_node_id FROM kanban_supports s WHERE $%[2]d <> ''
	),
	fenced(id) AS (
		SELECT id FROM fenced_roots
		UNION ALL
		SELECT n2.id FROM nodes n2 JOIN fenced f ON n2.parent_id = f.id
	),
	scope(node_id) AS (
		SELECT DISTINCT kf.kanban_node_id FROM kanban_families kf WHERE $%[2]d <> ''
	),
	%[3]s,
	above_pool(kanban, family_id, above) AS (
		SELECT kf.kanban_node_id, kf.family_id, COUNT(lb.id) - kf.pool
		  FROM kanban_families kf
		  JOIN nodes ag ON ag.id = kf.kanban_node_id
		  JOIN (
			SELECT sp.kanban, sp.cart FROM spoken sp WHERE NOT sp.asked
			UNION ALL
			SELECT st.kanban, st.cart FROM standing st
			  LEFT JOIN spoken sp ON sp.kanban = st.kanban AND sp.cart = st.cart
			 WHERE sp.cart IS NULL
		  ) lc ON lc.kanban = kf.kanban_node_id
		  JOIN bins lb ON lb.id = lc.cart
		  JOIN bin_types lt ON lt.id = lb.bin_type_id AND lt.family_id = kf.family_id
		 WHERE ag.name <> $%[2]d
		 GROUP BY kf.kanban_node_id, kf.family_id, kf.pool
		HAVING COUNT(lb.id) > kf.pool
	),
	%[4]s `, helpers.StrictFencesSQL(fmt.Sprintf("$%d", processParam)), originParam, KanbanLoopCTEs(kindParam),
		nodetree.SlotsBelow("pool_slot", "SELECT DISTINCT kanban FROM above_pool"))
}

// NotFencedArm keeps a candidate out of the fenced set, but for a cart above its kanban's pool
// on that kanban's own slot. Assumes FencedNodesCTE's CTEs are in scope, and bt the cart's type.
// It is find-side only: a count that hid a fenced carrier would order carriers nothing cancels.
// PIN: TestFence_CountIsUnfenced
func NotFencedArm() string {
	return `
	  AND (b.node_id NOT IN (SELECT id FROM fenced)
	       OR ` + abovePoolCartSQL() + `)`
}

// abovePoolCartSQL is true for a cart b (type bt) on a slot of a kanban (nodetree.SlotsBelow, a
// lane's included) whose loop holds more of its family than its pool. One spelling for the arm
// that admits it and the order that takes it first. Assumes FencedNodesCTE's CTEs are in scope.
// PIN: TestFence_AnAbovePoolCartInALane
func abovePoolCartSQL() string {
	return `EXISTS (SELECT 1 FROM above_pool ap JOIN pool_slot ps ON ps.root = ap.kanban
	                   WHERE ps.id = b.node_id AND ap.family_id = bt.family_id)`
}

// EmptyCarrierWhere is the WHERE every empty finder opens with, asked on behalf
// of no destination: an unheld, unstaged carrier with no payload code (the
// manifest is not read) at a live node, less what sourcing must not take, so a
// count over it agrees with the finders. A carrier on a claim's own position
// (its line or paired node) is that cell's working stock, moved by its own
// orders. One on a live loader's position (a home, a window or a buffer) is that
// loader's, which reaches it through its pool tier or a move naming the node. A
// bare carrier holds no container (docs/terminology.md, "Bare bin type"), and
// one on quality hold waits for its containment move. Arms append to it; nothing
// composes in front of it.
// PIN: TestEmptyScan_SkipsACellsOwnPosition, TestEmptyScan_SkipsAPressCellsPairedPositions, TestEmptyScan_SkipsALiveLoadersOwnPosition
// PIN: TestFinderPin_LoaderPoolFillTakesAnEmptyOnItsOwnHome, TestFinderPin_MoveTakesTheEmptyOnALoaderWindow
// PIN: TestEmptyScan_NeverOffersABareCarrier, TestTier4_NeverOffersABareCart, TestDedicatedPool_NeverDrawsABareCart
var EmptyCarrierWhere = emptyCarrierWhere("NULL", "NULL", "NULL")

// EmptyCarrierWhereFor is EmptyCarrierWhere asked on behalf of the delivery node
// in parameter destParam (0 = no destination, which exempts nothing): a buffer
// of the loader that owns the destination is not kept out. A dedicated loader's
// homes are refilled from its buffers, often through a group whose subtree holds
// them, and that refill (source the group, delivery the home) never reaches the
// loader-pool tier. Another loader's positions, and the requesting loader's
// other homes, stay out: an empty on a home waits to be loaded there.
// PIN: TestEmptyScan_AHomeDrawsFromItsOwnLoadersBuffer, TestFinderPin_HomeRefillFromGroupTakesItsLoadersBufferEmpty
func EmptyCarrierWhereFor(destParam int) string {
	return emptyCarrierWhere(fmt.Sprintf("$%d", destParam), "NULL", "NULL")
}

// EmptyCarrierWhereInGroup is EmptyCarrierWhereFor asked by a request naming its
// source group in parameter groupParam: the in-group finders and the level
// keeper's count, which pass the same group so the two agree. A position of a
// loader set "pulled directly by the process" is not kept out when it stands in
// the group asked (exact parentage): a pulled-directly stage 2's finished carts
// wait on its windows, which Core makes a group for the line to name
// (service/loader_two_stage.go). A request naming no group, or another one,
// takes nothing there, and a bare cart is still nobody's empty.
// PIN: TestPulledDirectly_FindersHandTheCartOnlyToItsGroup
func EmptyCarrierWhereInGroup(destParam, groupParam int) string {
	return emptyCarrierWhere(fmt.Sprintf("$%d", destParam), fmt.Sprintf("$%d", groupParam), "NULL")
}

// EmptyCarrierWhereInGroupFor is EmptyCarrierWhereInGroup asked for a part (the
// payload in parameter partParam), by FindEmptyCompatibleInGroup. A home of a
// dedicated-positions loader pinned to that part, standing in the group asked
// (exact parentage), is not kept out: a produce line naming the loader's group
// draws the empty its part's home holds, as it does naming the home. Another
// part's home, and every buffer of a loader other than the destination's, stay
// the loader's.
// PIN: TestLoaderGroup_AnEmptyPullTakesItsPartsHomeOnly
func EmptyCarrierWhereInGroupFor(destParam, groupParam, partParam int) string {
	return emptyCarrierWhere(fmt.Sprintf("$%d", destParam), fmt.Sprintf("$%d", groupParam), fmt.Sprintf("$%d", partParam))
}

// linePositionSQL is true when the node aliased n is a claim's own position:
// its line or paired node. A carrier there belongs to that cell
// (EmptyCarrierWhere).
const linePositionSQL = `EXISTS (SELECT 1 FROM style_claims sc
	                  WHERE n.name IN (sc.core_node_name, sc.paired_core_node))`

// IsLinePosition reports whether nodeName is a claim's own position, by the
// predicate the empty scan and the partial fetch exclude a carrier with.
func IsLinePosition(db *sql.DB, nodeName string) (bool, error) {
	var is bool
	err := db.QueryRow(`SELECT `+linePositionSQL+` FROM (SELECT $1::text AS name) n`, nodeName).Scan(&is)
	return is, err
}

// emptyCarrierWhere renders the family: destExpr, groupExpr and partExpr are the
// destination node id, the group and the part asked, each "NULL" for none. A
// home whose clear is running (helpers.LiveClearOnNodeSQL) is not kept out, for
// any asker, while nobody holds its carrier: the clear holds it when it moves
// it, a pull that takes it holds it, and an ended clear has no live parent. The
// live loader positions are a NOT IN (sound: position_node_id and b.node_id are
// NOT NULL), hashed once only while every expression is a parameter or NULL; a
// column (KanbanResidentsOfTypeSQL's kt.kanban) runs it again for each row.
// A level is of EMPTIES: this WHERE is one of the five fragments a kanban of fulls would widen.
// PIN: TestClearHome_TheExemptionClosesWhenTheJobEnds_WithNoWrite
func emptyCarrierWhere(destExpr, groupExpr, partExpr string) string {
	return `
	WHERE ` + SourceableStatusSQL + ` AND b.status <> 'staged'
	  AND ` + BinUnheldSQL + `
	  AND b.node_id IS NOT NULL
	  AND ` + BinAtLiveNodeSQL + `
	  AND COALESCE(b.payload_code, '') = ''
	  AND NOT ` + linePositionSQL + `
	  AND b.node_id NOT IN (SELECT h.position_node_id FROM bin_loader_homes h
	                        JOIN bin_loaders l ON l.id = h.loader_id WHERE l.archived_at IS NULL
	                          AND NOT (h.home_kind = 'buffer' AND h.loader_id IN (
	                            SELECT d.loader_id FROM bin_loader_homes d WHERE d.position_node_id = ` + destExpr + `))
	                          AND NOT (l.pulled_directly AND h.position_node_id IN (
	                            SELECT g.id FROM nodes g WHERE g.parent_id = ` + groupExpr + `))
	                          AND NOT (h.home_kind = '` + protocol.LoaderHomeKindHome + `' AND h.payload_code <> ''
	                            AND h.payload_code = COALESCE(` + partExpr + `, '')
	                            AND l.layout = '` + protocol.LoaderLayoutDedicatedPositions + `'
	                            AND h.position_node_id IN (SELECT g.id FROM nodes g WHERE g.parent_id = ` + groupExpr + `))
	                          AND NOT ` + helpers.LiveClearOnNodeSQL(`(SELECT cn.name FROM nodes cn WHERE cn.id = h.position_node_id)`) + `)
	  AND NOT bt.bare
		  AND ` + helpers.BinNotOnQualityHoldSQL
}

// OfTypeArm narrows to one carrier type, matched on code: the finders' callers
// and the keeper's level rows (kanban.TypeLevel.BinTypeCode) hold a code, and an
// id-keyed arm would be a second spelling of "of this type".
func OfTypeArm(typeParam int) string {
	return fmt.Sprintf(`
	  AND bt.code = $%d`, typeParam)
}

// OfTypesArm narrows to a SET of carrier types, matched on code as OfTypeArm
// is; the parameter is a text array. Its reader is a loader that declared no
// carrier mix and whose payloads may ride more than one type
// (plan.Finder.wantedEmpty).
func OfTypesArm(typesParam int) string {
	return fmt.Sprintf(`
	  AND bt.code = ANY($%d)`, typesParam)
}

// InGroupArm narrows to carriers standing in a group's subtree (a descendants(id)
// CTE in scope: nodetree.DescendantsOf, which leaves the group itself out), or on
// a home with a live clear of the loader that owns the destination (the node id
// in parameter destParam). A home's clear (dispatch/clear_home.go) offers its
// empty to the loader's waiting pulls first, and those source from the loader's
// inbound group, which may not hold the homes. No other loader's homes are
// admitted, nor anything when no clear runs or the destination is no loader
// position; the rest of the WHERE still judges the carrier.
// PIN: TestClearHome_DemandArm_TheLoadersOwnPull
func InGroupArm(destParam int) string {
	return fmt.Sprintf(`
	  AND (b.node_id IN (SELECT id FROM descendants)
	       OR b.node_id IN (SELECT h.position_node_id FROM bin_loader_homes h
	                        JOIN bin_loaders l ON l.id = h.loader_id AND l.archived_at IS NULL
	                        JOIN nodes cn ON cn.id = h.position_node_id
	                        WHERE h.loader_id IN (SELECT d.loader_id FROM bin_loader_homes d WHERE d.position_node_id = $%d)
	                          AND `, destParam) + helpers.LiveClearOnNodeSQL("cn.name") + `))`
}

// InZoneArm narrows to one zone. See the note on FindEmptyOfType for why a zone
// PREFERENCE exists at all.
func InZoneArm(zoneParam int) string {
	return fmt.Sprintf(`
	  AND n.zone = $%d`, zoneParam)
}

// ExcludeNodeArm drops one node, the destination: a same-node retrieve is an
// order the fleet cancels and the demand fires again. Zero excludes nothing.
// PIN: TestFindEmptyCompatible
func ExcludeNodeArm(nodeParam int) string {
	return fmt.Sprintf(`
	  AND ($%d = 0 OR b.node_id != $%d)`, nodeParam, nodeParam)
}

// EmptyOfTypeInGroupWhere is "an unclaimed empty carrier of one type, standing at
// a live node inside a group": EmptyCarrierWhereInGroup with OfTypeArm,
// InGroupArm and ExcludeNodeArm. FindEmptyOfTypeInGroup and
// CountEmptyOfTypeInGroup both interpolate this string, so the keeper cannot
// count a carrier the finder cannot see. Placeholders: $1 the type code, $2 the
// group node id (the descendants CTE's root too), $3 the destination and the
// node to exclude (0: none). The count passes 0, so neither exemption keyed on
// the destination (its loader's buffers, InGroupArm's cleared homes) counts as
// group stock. No fence and no dig arm enter it: the level is physical, how
// many carriers stand there, not how many one asker may take.
// PIN: TestEmptyOfTypeInGroup_CountAndFindAgree, TestFence_CountIsUnfenced, TestEmptyOfTypeInGroup_TheyPartOnlyUnderAForeignDig
var EmptyOfTypeInGroupWhere = EmptyCarrierWhereInGroup(3, 2) +
	OfTypeArm(1) + InGroupArm(3) + ExcludeNodeArm(3)

// SourceableStatusSQL and its siblings are store/internal/helpers' sourcing
// predicates under names callers outside store/ can import (Go's internal rule
// keeps them from helpers, and depguard keeps store's sub-packages from each
// other): one definition, in helpers/bin_sourceable.go, not second copies.
// SourceableStatusSQL is domain.BinStatus.Sourceable in SQL, an allow-list: the
// status column has no CHECK, so an off-spec value is not sourceable. A
// stricter reader composes on top, as the empty and full finders add
// `AND b.status <> 'staged'` so a scan cannot take a bin an operator works at.
// PIN: TestSourceableStatus_GoSQLAgree, TestSourceableStatus_OffSpecFailsClosed
const (
	SourceableStatusSQL       = helpers.SourceableStatusSQL
	NodeEnabledSQL            = helpers.NodeEnabledSQL
	BinPresentSQL             = helpers.BinPresentSQL
	BinAtLiveNodeSQL          = helpers.BinAtLiveNodeSQL
	BinUnheldSQL              = helpers.BinUnheldSQL
	BinUnclaimedSQL           = helpers.BinUnclaimedSQL
	BinInUndeclaredCarrierSQL = helpers.BinInUndeclaredCarrierSQL
)

// BinCarriesSourceableStockSQL — see helpers.BinCarriesSourceableStockSQL (a
// var: it composes StockSQL).
var BinCarriesSourceableStockSQL = helpers.BinCarriesSourceableStockSQL

// StockSQL — see helpers.StockSQL; for soakstat, which is outside store/.
func StockSQL(alias string) string { return helpers.StockSQL(alias) }

// PayloadBinTypeRuleArm — see helpers.PayloadBinTypeRuleArm.
func PayloadBinTypeRuleArm(payloadExpr string) string {
	return helpers.PayloadBinTypeRuleArm(payloadExpr)
}

// UndeclaredCarrierRuleSQL — see helpers.UndeclaredCarrierRuleSQL.
func UndeclaredCarrierRuleSQL(payloadExpr, binTypeExpr string) string {
	return helpers.UndeclaredCarrierRuleSQL(payloadExpr, binTypeExpr)
}

// BinSourceableSQL — see helpers.BinSourceableSQL.
func BinSourceableSQL(payloadExpr string) string {
	return helpers.BinSourceableSQL(payloadExpr)
}

// BinSourceableSQLFor — see helpers.BinSourceableSQLFor.
func BinSourceableSQLFor(payloadExpr, ownerExpr string) string {
	return helpers.BinSourceableSQLFor(payloadExpr, ownerExpr)
}

// AccessibleEmptyOrder is the trailing ORDER BY / LIMIT of an empty search with
// no height wanted and no rank, ordering compatible empties by least work to
// grab: a reachable slot first (helpers.ReachableSQL; the slot with no parent or
// no depth that it already reads as reachable is spelled out too), then the
// shallowest, then the bin id. Empties are fungible, so a buried one is taken
// only when every compatible empty is buried, and plan.Finder's post-find buried
// check then plans a reshuffle. A buried empty stands in a lane: a group's flat
// positions all stand at depth 1 (nodes.placedDepth, migration v214), so none
// is in front of another. Its terms read only the candidate's own node, so it
// binds no parameter. The finders reach it through preferredEmptyOrder.
// PIN: TestAccessibleEmptyOrder_TextUnchanged, TestPin_EveryEmptyFinderPrefersTheMouth, TestFindEmptyCompatible_BuriedEmptyIsLastResort
// PIN: TestDepth_ANodePutUnderAParentWithNoDepth, TestV214_TheGroupRowsAndDownPutsThemBack
var AccessibleEmptyOrder = `
	ORDER BY ` + accessibleEmptyTerms + `
	LIMIT 1`

// liftableSQL is true for a cart on the node at alias n that a robot can lift now: a node
// with no parent or no depth, or a lane slot nothing occupied stands in front of
// (helpers.ReachableSQL). The empty finders rank by it; the drain, the bare and the partial
// reads keep to it.
// PIN: TestAccessibleEmptyOrder_TextUnchanged
func liftableSQL(n string) string {
	return "(" + n + ".parent_id IS NULL OR " + n + ".depth IS NULL OR " + helpers.ReachableSQL(n) + ")"
}

// accessibleEmptyTerms are AccessibleEmptyOrder's sort keys, which
// preferredEmptyOrder ranks behind a height.
var accessibleEmptyTerms = liftableSQL("n") + ` DESC,
	         COALESCE(n.depth, 0) ASC,
	         b.id ASC`

// preferredEmptyOrder is the ORDER BY every empty finder appends. want is the
// height wanted, in layers of totes, compared in totes against each candidate's
// own type (layers × bt.totes_per_layer). Ahead of AccessibleEmptyOrder's terms:
// a known count before an unknown one (no count, or a type with no totes per
// layer, goes last); at least the want before fewer; then nearest: the exact
// height, the shortest taller, the tallest shorter. It ranks and does not
// filter: what a want excludes is HeightArm's, appended before it by emptyTail.
// With no height said it is AccessibleEmptyOrder byte for byte and binds no
// argument. A dedicated loader's pool ranks by the same ladder in Go
// (binsource.rank); a rung changed here is changed there.
// PIN: TestPreferredEmptyOrder_NoWantIsToday, TestEmptyFinders_HeightLadder, TestEmptyFinders_OnlyShorterOrUnknownStillFound
// PIN: TestEmptyFinders_CountAndFindAgreeWithAWant, TestHeightLadder_ThePoolAgreesWithTheFinders
func preferredEmptyOrder(a *emptyQueryArgs, want domain.Height) string {
	return rankedEmptyOrder(a, want, "")
}

// rankedEmptyOrder is preferredEmptyOrder with a sort term ahead of everything
// (EmptyFence.rankTerm), which a keeper's ask has.
// PIN: TestKanbanSources_TheKeepersFind
func rankedEmptyOrder(a *emptyQueryArgs, want domain.Height, rank string) string {
	layers, ok := want.Stated()
	if !ok {
		if rank == "" {
			return AccessibleEmptyOrder
		}
		return `
	ORDER BY ` + rank + accessibleEmptyTerms + `
	LIMIT 1`
	}
	totes := fmt.Sprintf("($%d::int * bt.totes_per_layer)", a.add(layers))
	return `
	ORDER BY ` + rank + `(b.totes_on_cart IS NULL OR bt.totes_per_layer IS NULL) ASC,
	         (b.totes_on_cart < ` + totes + `) ASC,
	         abs(b.totes_on_cart - ` + totes + `) ASC,
	         ` + accessibleEmptyTerms + `
	LIMIT 1`
}

// ScanBin reads a single bin row (including joined bin_type code + node name).
// Exported for cross-aggregate readers at the outer store/ level.
func ScanBin(row interface{ Scan(...any) error }) (*Bin, error) {
	var b Bin
	var nodeID, claimedBy, reservedBy sql.NullInt64
	var manifest sql.NullString
	err := row.Scan(&b.ID, &b.BinTypeID, &b.Label, &b.Description, &nodeID, &b.Status, &claimedBy,
		&b.StagedAt, &b.StagedExpiresAt,
		&b.PayloadCode, &manifest, &b.UOPRemaining, &b.DeltaEpoch, &b.ManifestConfirmed,
		&b.Locked, &b.LockedBy, &b.LockedAt, &b.LastCountedAt, &b.LastCountedBy,
		&b.LoadedAt, &b.AnomalyAt, &b.AnomalyNote, &b.CreatedAt, &b.UpdatedAt, &b.BinTypeCode, &b.NodeName, &b.UOPCapacity,
		&b.CarrierRequiredRobotGroup, &b.BinTypeBare, &b.BinFamilyID, &b.PayloadRobotGroup,
		&b.PayloadNearEmptyEnabled, &b.PayloadNearEmptyGroup, &b.PayloadNearEmptyPct,
		&reservedBy, &b.QualityHold, &b.AtSyntheticNode, &b.AtDisabledNode, &b.TotesOnCart, &b.TotesPerLayer, &b.HeldSince,
		&b.LostByHand)
	if err != nil {
		return nil, err
	}
	if reservedBy.Valid {
		b.HasPendingReservation = true
		b.PendingReservedBy = &reservedBy.Int64
	}
	if nodeID.Valid {
		b.NodeID = &nodeID.Int64
	}
	if claimedBy.Valid {
		b.ClaimedBy = &claimedBy.Int64
	}
	if manifest.Valid {
		b.Manifest = &manifest.String
	}
	return &b, nil
}

func scanBins(rows *sql.Rows) ([]*Bin, error) {
	var bins []*Bin
	for rows.Next() {
		b, err := ScanBin(rows)
		if err != nil {
			return nil, err
		}
		bins = append(bins, b)
	}
	return bins, rows.Err()
}

// CreateAt inserts bins in one transaction, all or none, setting each b.ID on
// success, and runs onPlaced for each with what its INSERT returned
// (helpers.ArrivalReturningSQL): a bin made at a node comes to rest there, so
// the station binding at it is told in the transaction that made it (nil tells
// nobody). The creates on Core's bins pages (BinService.Create, CreateBatch).
// Each bin made at a node a station claims is a placement
// (helpers.WritePlacementTx), the stations locked before the first INSERT.
// PIN: TestCreate_AtASeatLandsThere
func CreateAt(db *sql.DB, bs []*Bin, onPlaced helpers.OnPlaced) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	intents := make([]helpers.MoveIntent, len(bs))
	for i, b := range bs {
		if b.NodeID != nil {
			intents[i].To = *b.NodeID
		}
	}
	moves, err := helpers.LockMovesTx(tx, intents...)
	if err != nil {
		return err
	}
	ids := make([]int64, len(bs))
	for i, b := range bs {
		placed := helpers.Placed{}
		if err := helpers.ScanPlaced(tx.QueryRow(`INSERT INTO bins (bin_type_id, label, description, node_id, status)
			VALUES ($1, $2, $3, $4, $5) `+helpers.ArrivalReturningSQL+`, id`,
			b.BinTypeID, b.Label, b.Description, helpers.NullableInt64(b.NodeID), b.Status), &placed, &ids[i]); err != nil {
			return fmt.Errorf("create bin %q: %w", b.Label, err)
		}
		placed.BinID = ids[i]
		if err := helpers.WritePlacementTx(tx, moves, helpers.Placement{Seq: placed.PlacedSeq, BinID: ids[i],
			Source: helpers.PlacedByCreate, To: intents[i].To}); err != nil {
			return err
		}
		if onPlaced != nil {
			if err := onPlaced(tx, placed); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for i, b := range bs {
		b.ID = ids[i]
	}
	return nil
}

// Create inserts a new bin row and sets b.ID on success, telling no station
// and declaring no count: the seeder's and the test fixtures' door (the seeder
// seeds the Edge directly). A create on Core's pages goes through CreateAt.
func Create(db *sql.DB, b *Bin) error {
	id, err := helpers.InsertID(db, `INSERT INTO bins (bin_type_id, label, description, node_id, status) VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		b.BinTypeID, b.Label, b.Description, helpers.NullableInt64(b.NodeID), b.Status)
	if err != nil {
		return fmt.Errorf("create bin: %w", err)
	}
	b.ID = id
	return nil
}

// TotesEdit is the bin edit's count of totes on the cart; the struct lives in
// shingocore/domain so the www door can name it.
type TotesEdit = domain.TotesEdit

// Edited is what a bin edit leaves for the ledger: the bin's count, payload
// and node as they stand; the from and to type codes when the edit changed the
// type (as the CLEAR records a re-stamp); and the count of totes before and
// after when the edit changed it (nil is unknown).
type Edited struct {
	UOP         int
	PayloadCode string
	NodeID      *int64

	Retyped          bool
	FromCode, ToCode string

	TotesChanged       bool
	TotesFrom, TotesTo *int
}

// Update is the bin edit, on the caller's transaction: it writes the fields the
// edit names and nothing else (a nil pointer leaves its column alone), and the
// caller writes the ledger rows from the Edited it returns in the same
// transaction (store.DB.UpdateBin). It writes neither node_id nor status, which
// have their own doors (helpers.PlaceBinTx and the moves; UpdateStatus, Stage,
// ReleaseStaged, Retire). A re-type re-derives undeclared_carrier_at against the
// new type (COALESCE keeps the first stamp; a carrier with no payload has
// nothing to judge) and blanks the count of totes, which is read against the
// type's totes per layer; otherwise totes sets it. The row is read and locked
// first when the edit names a type or a count, for the from values.
// PIN: TestBinService_Update_WritesOnlyWhatItEdits, TestBinEdit_ReTypeOfALoadedBinRecomputesUndeclaredCarrier, TestBinEdit_TotesOnCart
func Update(tx *sql.Tx, binID int64, label, description *string, binTypeID *int64, totes *TotesEdit) (Edited, error) {
	var (
		fromID    int64
		fromCode  string
		fromTotes *int
	)
	if binTypeID != nil || totes != nil {
		if err := tx.QueryRow(`SELECT b.bin_type_id, COALESCE(bt.code, ''), b.totes_on_cart
			FROM bins b LEFT JOIN bin_types bt ON bt.id = b.bin_type_id
			WHERE b.id=$1 FOR UPDATE OF b`, binID).Scan(&fromID, &fromCode, &fromTotes); err != nil {
			return Edited{}, fmt.Errorf("read bin %d type: %w", binID, err)
		}
	}
	retyped := binTypeID != nil && *binTypeID != fromID
	writeTotes := retyped || totes != nil
	var toTotes *int
	if !retyped && totes != nil {
		toTotes = totes.To
	}

	var e Edited
	var nodeID sql.NullInt64
	var toCode string
	err := tx.QueryRow(`UPDATE bins SET
		label=COALESCE($2, label),
		description=COALESCE($3, description),
		bin_type_id=COALESCE($4::bigint, bin_type_id),
		undeclared_carrier_at = CASE
		    WHEN $4::bigint IS NULL THEN undeclared_carrier_at
		    WHEN payload_code <> '' AND `+helpers.UndeclaredCarrierRuleSQL("payload_code", "$4::bigint")+`
		    THEN COALESCE(undeclared_carrier_at, NOW())
		    ELSE NULL END,
		totes_on_cart = CASE WHEN $6::boolean THEN $7::integer ELSE totes_on_cart END,
		updated_at=$5
		WHERE id=$1
		RETURNING uop_remaining, payload_code, node_id,
		    COALESCE((SELECT code FROM bin_types WHERE id = bins.bin_type_id), '')`,
		binID, label, description, binTypeID, clock.Now().UTC(), writeTotes, toTotes).Scan(&e.UOP, &e.PayloadCode, &nodeID, &toCode)
	if err != nil {
		return Edited{}, fmt.Errorf("update bin %d: %w", binID, err)
	}
	if nodeID.Valid {
		e.NodeID = &nodeID.Int64
	}
	if retyped {
		e.Retyped = true
		e.FromCode, e.ToCode = fromCode, toCode
	}
	if writeTotes && !sameCount(fromTotes, toTotes) {
		e.TotesChanged = true
		e.TotesFrom, e.TotesTo = fromTotes, toTotes
	}
	return e, nil
}

// sameCount reports whether two nullable counts are equal, unknown included.
func sameCount(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// Delete removes a bin row outright. Operational flows go through
// Retire instead — physical-row deletes break FK relationships to any
// table that points to bins.id (claims, order history, audit, transit
// tracking) and so are reserved for admin/DBA recovery paths where
// the caller has guaranteed those relationships are absent.
func Delete(db *sql.DB, id int64) error {
	_, err := db.Exec(`DELETE FROM bins WHERE id=$1`, id)
	return err
}

// Retire marks a bin retired and vacates its node in one UPDATE, so the readers
// that scope by node or filter retired no longer see it; views that need
// retired bins read List with a status filter. In one transaction it reads the
// node the bin stands at and locks its stations (helpers.LockMovesTx), retires
// it off that node (re-checked) with a placement stamp drawn in the UPDATE,
// writes the placement where a station claims the node, and runs onLeft with
// the node (nil tells nobody), so the seat the carrier left is told with the
// retire or not at all. A bin at no node tells nobody; a second call succeeds.
// It returns the node's name when a station claims it (Moves.Claimed), else "".
// Its caller is BinService.Retire.
// PIN: TestRetire_AtASeatTellsTheNodeItLeft, TestPlacement_ALiftAndARetireArePlacementsAtTheNodeLeft
// PIN: TestBinAction_Retire_AtANodeAStationClaimsSaysToRemoveTheBin
func Retire(db *sql.DB, id int64, onLeft helpers.OnLeft) (string, error) {
	tx, err := db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	moves, err := helpers.LockMovesTx(tx, helpers.MoveIntent{BinID: id})
	if err != nil {
		return "", fmt.Errorf("read bin %d's node for its retire: %w", id, err)
	}
	if !moves.From(id).Found {
		return "", nil
	}
	left := helpers.Left{BinID: id}
	from, err := moves.Rechecked(tx, id, func(from helpers.FromNode) error {
		return tx.QueryRow(`UPDATE bins SET status='retired', node_id=NULL, updated_at=$2 WHERE id=$1 AND `+
			helpers.NodeIsSQL("$3")+` RETURNING nextval('bin_placement_seq'), `+helpers.NodeNotASeatAtSQL("$3"),
			id, clock.Now().UTC(), helpers.NullNode(from.ID)).Scan(&left.PlacedSeq, &left.NotASeat)
	})
	if errors.Is(err, sql.ErrNoRows) && !from.Found {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	left.NodeName = from.Name
	if err := helpers.WritePlacementTx(tx, moves, helpers.Placement{Seq: left.PlacedSeq, BinID: id,
		Source: helpers.PlacedByRetire, From: from.ID}); err != nil {
		return "", err
	}
	if onLeft != nil && left.NodeName != "" {
		if err := onLeft(tx, left); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if !moves.Claimed(from.ID) {
		return "", nil
	}
	return from.Name, nil
}

// CatchUpPlacementSeq moves bin_placement_seq up to high, the highest
// placement stamp an Edge's seats were told (protocol.EdgeHeartbeat
// PlacedSeqHigh), when the sequence is behind it (a Core restored from a
// backup), so the next placement outranks every stamp an Edge holds. The
// stamps it moves past name placements Core lost: a draw told one stands on
// the Edge's word while Core holds no higher stamp at its node (row 1,
// stationlog.whoseParts). from is where it stood; moved is false, nothing
// written, when it was not behind. Not atomic with a nextval beside it: a
// stamp drawn between the read and the move can be drawn again, which only a
// sequence already within a placement or two of high can meet.
// PIN: TestHeartbeat_AStampPastTheSequenceMovesItUp, TestRestore_ADrawToldAPlacementCoreLostStandsOnTheEdgesWord
func CatchUpPlacementSeq(db *sql.DB, high int64) (from int64, moved bool, err error) {
	var to int64
	err = db.QueryRow(`SELECT last_value, setval('bin_placement_seq', $1) FROM bin_placement_seq
		WHERE last_value < $1 OR (last_value = $1 AND NOT is_called)`, high).Scan(&from, &to)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return from, err == nil, err
}

// Get fetches a bin by ID with its joined bin_type code and node name, on the
// database or on a caller's transaction.
func Get(db helpers.QueryRower, id int64) (*Bin, error) {
	row := db.QueryRow(fmt.Sprintf(`%s WHERE b.id=$1`, BinJoinQuery), id)
	return ScanBin(row)
}

// GetByLabel fetches a bin by its unique label.
func GetByLabel(db *sql.DB, label string) (*Bin, error) {
	row := db.QueryRow(fmt.Sprintf(`%s WHERE b.label=$1`, BinJoinQuery), label)
	return ScanBin(row)
}

// List returns every bin ordered by ID descending.
func List(db *sql.DB) ([]*Bin, error) {
	rows, err := db.Query(fmt.Sprintf(`%s ORDER BY b.id DESC`, BinJoinQuery))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBins(rows)
}

// ResidentFirstSQL is the one spelling of "resident": the bins at a node that
// count are those not retired, and the one a seat's word names, the resident,
// is the newest, so the rows come highest id first. It follows the node filter
// of a query over bins b. The Edge's bins feed row (ListByNodes, whose first
// row per node the feed shows) and service.BinService.Reseat read it, so the
// feed and a re-announce name the same carrier.
// PIN: TestResident_TheFeedAndReseatNameTheSameCarrier
const ResidentFirstSQL = `b.status != 'retired' ORDER BY b.id DESC`

// ListByNode returns the non-retired bins at a node, resident first
// (ResidentFirstSQL). Retired bins are left out so occupancy and the
// swap-or-move decision do not see a retired carrier at its old node (Retire
// also vacates it); views that need retired bins read List with a status filter.
func ListByNode(db *sql.DB, nodeID int64) ([]*Bin, error) {
	rows, err := db.Query(fmt.Sprintf(`%s WHERE b.node_id=$1 AND %s`, BinJoinQuery, ResidentFirstSQL), nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBins(rows)
}

// ListByNodes is ListByNode across several nodes in one statement, resident
// first per node (ResidentFirstSQL), for the readers that judge many positions
// at once (the dedicated loader's pool and the Edge's bins feed among them).
func ListByNodes(db helpers.RowsQuerier, nodeIDs []int64) ([]*Bin, error) {
	if len(nodeIDs) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(nodeIDs))
	args := make([]any, len(nodeIDs))
	for i, id := range nodeIDs {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = id
	}
	query := fmt.Sprintf(`%s WHERE b.node_id IN (%s) AND %s`,
		BinJoinQuery, strings.Join(placeholders, ","), ResidentFirstSQL)
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBins(rows)
}

// CountByNode returns how many non-retired bins sit at the given node.
// Same retired-bin exclusion rationale as ListByNode.
func CountByNode(db *sql.DB, nodeID int64) (int, error) {
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM bins WHERE node_id=$1 AND status != 'retired'`, nodeID).Scan(&count)
	return count, err
}

// ListByClaim returns the non-retired bins an order claims, in bin id order. The
// claim is the order's pointer to its bins wherever they stand, _TRANSIT
// included, and a complex order's bins are several rows. Release's fallback
// (Dispatcher.findFallbackBinAtSource) and the dig releases read it.
func ListByClaim(db *sql.DB, orderID int64) ([]*Bin, error) {
	rows, err := db.Query(fmt.Sprintf(`%s WHERE b.claimed_by=$1 AND b.status != 'retired' ORDER BY b.id`, BinJoinQuery), orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBins(rows)
}

// ListAnomalousTransitBins returns the non-retired bins on a synthetic node with
// no claim, stamped ones first: a bin nowhere physical that no order owns, for
// the operator to recover (a healthy bin in flight is claimed by its order).
// Every synthetic node, not only _TRANSIT, since a group or a lane root is no
// place a bin can be; and no anomaly stamp is required, since an unstamped stray
// is the one nobody noticed. A bin on a carrier node (_ROBOT:<vehicle>) is left
// out: it rides a robot, located exactly. The name predates the widening.
// PIN: TestListAnomalies_SeesAStrayOnAnySyntheticNode, TestAnomalies_ExcludeBinsRidingARobot
func ListAnomalousTransitBins(db *sql.DB) ([]*Bin, error) {
	// Concatenated, not Sprintf'd: NotCarrierNodeSQL contains a LIKE pattern
	// ending `%'`, which Sprintf reads as a verb.
	rows, err := db.Query(BinJoinQuery + ` WHERE b.claimed_by IS NULL AND n.is_synthetic AND b.status != 'retired'
		AND ` + NotCarrierNodeSQL + ` ORDER BY b.anomaly_at NULLS LAST, b.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBins(rows)
}

// CarrierNodePrefix names the per-robot synthetic nodes a bin rides on while it
// is still on that robot's deck: `_ROBOT:<vehicle>`. One spelling for this
// package's queries, the engine's sweeps and BinService, so they cannot drift
// apart; www, which may not import the store, keeps a byte-identical copy
// (its carrierNodePrefix).
const CarrierNodePrefix = "_ROBOT:"

// CarrierNodeSQL / NotCarrierNodeSQL match (or exclude) the carrier nodes by
// name. The underscore is escaped: `_` is LIKE's one-character wildcard, so a
// bare `LIKE '_ROBOT:%'` would match any character before ROBOT:.
const (
	CarrierNodeSQL    = `n.name LIKE '\_ROBOT:%' ESCAPE '\'`
	NotCarrierNodeSQL = `n.name NOT LIKE '\_ROBOT:%' ESCAPE '\'`
)

// CountByAllNodes returns a map of node_id -> bin count for all nodes that have bins.
func CountByAllNodes(db *sql.DB) (map[int64]int, error) {
	rows, err := db.Query(`SELECT node_id, COUNT(*) FROM bins WHERE node_id IS NOT NULL GROUP BY node_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[int64]int)
	for rows.Next() {
		var nodeID int64
		var count int
		if err := rows.Scan(&nodeID, &count); err != nil {
			return nil, err
		}
		counts[nodeID] = count
	}
	return counts, rows.Err()
}

// NodeTileState is domain.NodeTileState, a node tile's summary flags, under the
// name NodeTileStates and its callers use.
type NodeTileState = domain.NodeTileState

// NodeTileStates returns per-node tile rendering state for all nodes that have bins.
func NodeTileStates(db *sql.DB) (map[int64]NodeTileState, error) {
	rows, err := db.Query(`SELECT b.node_id,
		MAX(CASE WHEN b.manifest IS NOT NULL AND b.manifest_confirmed = true THEN 1 ELSE 0 END),
		MAX(CASE WHEN b.manifest IS NULL OR b.manifest_confirmed = false THEN 1 ELSE 0 END),
		MAX(CASE WHEN b.claimed_by IS NOT NULL THEN 1 ELSE 0 END),
		MAX(CASE WHEN b.status = 'staged' THEN 1 ELSE 0 END),
		MAX(CASE WHEN b.status IN ('maintenance', 'flagged') THEN 1 ELSE 0 END)
		FROM bins b
		WHERE b.node_id IS NOT NULL AND b.status != 'retired'
		GROUP BY b.node_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := make(map[int64]NodeTileState)
	for rows.Next() {
		var nodeID int64
		var hasPayload, hasEmptyBin, claimed, staged, maintenance int
		if err := rows.Scan(&nodeID, &hasPayload, &hasEmptyBin, &claimed, &staged, &maintenance); err != nil {
			return nil, err
		}
		states[nodeID] = NodeTileState{
			HasPayload:  hasPayload == 1,
			HasEmptyBin: hasEmptyBin == 1,
			Claimed:     claimed == 1,
			Staged:      staged == 1,
			Maintenance: maintenance == 1,
		}
	}
	return states, rows.Err()
}

// MoveAndClearStaging relocates a bin and, when clearStaging is set, drops a
// stale staged status, in one transaction. The clear composes arrival's guard
// (helpers.StagingOwnsStatusSQL), so it flips only a status the staging machine
// owns. A hand move bypasses the arrival paths that re-derive staging, so the
// caller sets clearStaging for a staged bin landing on a storage slot
// (BinService.move decides it). Test fixtures call it through
// store.DB.MoveBinClearingStaging; the production hand move is
// MoveByHandAnnounced.
// PIN: TestMoveAndClearStaging_StatusOnlyFromAvailableOrStaged
func MoveAndClearStaging(db *sql.DB, binID, toNodeID int64, clearStaging bool) error {
	return move(db, binID, toNodeID, clearStaging, false, helpers.PlacedByMove, nil)
}

// MoveByHandAnnounced is the hand move (MoveAndClearStaging's statement) with the
// landing verb, onPlaced, run in the move's transaction, so the drop's outbox
// row commits with it. offTransit is a bin coming off _TRANSIT or a robot's
// carrier node onto a real node: the move clears anomaly_at and anomaly_note
// with it, since both describe a bin nobody could locate (BinService.move).
// source is the writer its placement row names (helpers.PlacedByHandMove and
// its kin).
func MoveByHandAnnounced(db *sql.DB, binID, toNodeID int64, clearStaging, offTransit bool, source string, onPlaced helpers.OnPlaced) error {
	return move(db, binID, toNodeID, clearStaging, offTransit, source, onPlaced)
}

// errNotMoved is a move's read finding the bin already at its destination, or
// gone: the move writes nothing.
var errNotMoved = errors.New("the bin is already there")

// move reads the node the bin stands at and locks its stations and the
// destination's (helpers.LockMovesTx), moves the bin off that node (re-checked
// in the UPDATE, once re-read), and writes the placement in the same
// transaction, before onPlaced, which gets the node left as Placed.FromNode.
// A bin another move took before both writes is refused (movedElsewhere), as
// is one its read did not find; one found at the destination is "already at
// node".
// PIN: TestPlacement_ALiftAndARetireArePlacementsAtTheNodeLeft
// PIN: TestMoveByHand_ACartDeletedFirstIsNotToldAlreadyThere
func move(db *sql.DB, binID, toNodeID int64, clearStaging, clearAnomaly bool, source string, onPlaced helpers.OnPlaced) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	moves, err := helpers.LockMovesTx(tx, helpers.MoveIntent{BinID: binID, To: toNodeID})
	if err != nil {
		return err
	}

	// The landing's fields come back from the move's own statement
	// (helpers.ArrivalReturningSQL), so announcing it costs no read.
	placed := helpers.Placed{BinID: binID}
	from, err := moves.Rechecked(tx, binID, func(from helpers.FromNode) error {
		if from.ID == toNodeID || !from.Found {
			return errNotMoved
		}
		return helpers.ScanPlaced(tx.QueryRow(`UPDATE bins SET node_id=$1, updated_at=$3 WHERE id=$2 AND `+
			helpers.NodeIsSQL("$4")+` `+helpers.ArrivalReturningSQL,
			toNodeID, binID, clock.Now().UTC(), helpers.NullNode(from.ID)), &placed)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return movedElsewhere(tx, binID)
	}
	if errors.Is(err, errNotMoved) && !from.Found {
		return fmt.Errorf("bin %d was not moved: it was deleted first", binID)
	}
	if errors.Is(err, errNotMoved) {
		return fmt.Errorf("bin %d is already at node %d", binID, toNodeID)
	}
	if err != nil {
		return err
	}
	placed.FromNode = from.Name
	if err := helpers.WritePlacementTx(tx, moves, helpers.Placement{Seq: placed.PlacedSeq, BinID: binID,
		Source: source, From: from.ID, To: toNodeID}); err != nil {
		return err
	}

	if clearStaging {
		if _, err := tx.Exec(`UPDATE bins SET `+helpers.AvailableSetSQL+` WHERE id=$2 AND `+helpers.StagingOwnsStatusSQL, clock.Now().UTC(), binID); err != nil {
			return err
		}
	}
	if clearAnomaly {
		if _, err := tx.Exec(`UPDATE bins SET anomaly_at=NULL, anomaly_note='', updated_at=$2 WHERE id=$1`, binID, clock.Now().UTC()); err != nil {
			return err
		}
	}
	if onPlaced != nil {
		if err := onPlaced(tx, placed); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// movedElsewhere is move's refusal when its write missed twice: another write
// took the bin between each read and its write, so the bin was not moved. It
// says where the bin stands now (or that it was retired), read in the move's
// transaction.
// PIN: TestMoveByHand_ACartAnotherMoveTookElsewhereIsNotToldAlreadyThere
func movedElsewhere(tx *sql.Tx, binID int64) error {
	var (
		at      sql.NullString
		retired bool
	)
	err := tx.QueryRow(`SELECT n.name, b.status = 'retired' FROM bins b LEFT JOIN nodes n ON n.id = b.node_id
		WHERE b.id = $1`, binID).Scan(&at, &retired)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("bin %d was not moved: it was deleted first", binID)
	case err != nil:
		return fmt.Errorf("bin %d was not moved: another move took it first; try again (where to: %w)", binID, err)
	case retired:
		return fmt.Errorf("bin %d was not moved: it was retired first", binID)
	case !at.Valid:
		return fmt.Errorf("bin %d was not moved: another move took it off its node first; try again", binID)
	}
	return fmt.Errorf("bin %d was not moved: another move took it to %s first; try again", binID, at.String)
}

// binExecer is satisfied by both *sql.DB and *sql.Tx, so the claim primitive can
// run standalone (Claim) or inside a caller's transaction (ClaimTx) — the latter
// lets the hard claim commit atomically with the reservation confirm.
type binExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

// Claim marks a bin claimed by an order, against double dispatch. It refuses a
// locked bin and one another order claims, and requires the order's pending
// reservation on the bin (placed by service.BinManifestService.ClaimForDispatch),
// so a claimer with no reservation cannot take it. It is owner-idempotent, as
// nodes.ClaimSlotTx is: a re-claim by the same order succeeds, so a claim that
// committed without its reservation's confirm heals on the next retry. An ended
// order is reservations.ErrOwnerEnded; a bin other than the one the order names,
// or one that has left its source, is reservations.ErrNotTheNamedBin.
// PIN: TestClaimRejectsWithoutReservation, TestConfirmHealsClaimedButPendingBin
func Claim(db *sql.DB, binID, orderID int64) error {
	return claimBin(db, binID, orderID)
}

// ClaimTx is Claim inside the caller's transaction, so the hard claim commits
// with the reservation's pending-to-confirmed flip.
func ClaimTx(tx *sql.Tx, binID, orderID int64) error {
	return claimBin(tx, binID, orderID)
}

func claimBin(db binExecer, binID, orderID int64) error {
	// The owner test runs before the bin row is locked: the liveness CTE is
	// evaluated ahead of the UPDATE's row locks (reservations.OwnerLiveSQL).
	var live, named bool
	var n int
	err := db.QueryRow(`WITH live AS (SELECT `+reservations.OwnerLiveSQL(1)+` AS ok),
		named AS (SELECT `+reservations.NamedBinSQL(1, 2)+` AS ok),
		upd AS (
		  UPDATE bins SET claimed_by=$1, updated_at=$3
		  WHERE id=$2 AND locked=false AND (claimed_by IS NULL OR claimed_by=$1)
		    AND `+reservations.HeldByOwnerSQL(reservations.KindBin, 1, 2)+`
		    AND (SELECT ok FROM live) AND (SELECT ok FROM named)
		  RETURNING 1)
		SELECT (SELECT ok FROM live), (SELECT ok FROM named), (SELECT count(*) FROM upd)`,
		orderID, binID, clock.Now().UTC()).Scan(&live, &named, &n)
	if err != nil {
		return err
	}
	if !live {
		return reservations.ErrOwnerEnded
	}
	if !named {
		return reservations.ErrNotTheNamedBin
	}
	if n == 0 {
		return fmt.Errorf("bin %d is locked, already claimed, or does not exist", binID)
	}
	return nil
}

// FindEmptyOfTypeInGroup returns an empty carrier of one bin type from a node
// group's subtree, for a want that names one type (plan.Finder.wantedEmpty): the
// typed twin of FindEmptyCompatibleInGroup. The type is in the query, not
// applied to the result: the group returns its best candidate, and one of the
// wrong type would mask every right one behind it. No payload rule, since the
// type is the requirement. A nested group's slots are candidates (DescendantsOf
// walks the subtree), while the retrieve resolver for a loaded carrier reads
// one level; docs/order-builder-dispatch.md, "What a group holds",
// says why neither side should change alone. want is the height wanted
// (preferredEmptyOrder), the zero Height none; every empty finder takes it so.
func FindEmptyOfTypeInGroup(db *sql.DB, binTypeCode string, groupNodeID, excludeNodeID int64,
	asker reservations.DigAsker, want domain.Height) (*Bin, error) {

	if binTypeCode == "" {
		return nil, sql.ErrNoRows
	}
	// No fence: a group-scoped need names its group, and whether the asker may
	// source there is the finder's disposition, with a cause. The dig exclusion
	// is about which lane inside the group is contended, which only the query
	// can see.
	a := &emptyQueryArgs{vals: []any{binTypeCode, groupNodeID, excludeNodeID}}
	q := nodetree.DescendantsOf(2) + " " + BinJoinQuery + EmptyOfTypeInGroupWhere +
		NotForeignDugArm(a.add(string(reservations.ModeDig)),
			a.add(asker.OrderID), a.add(asker.LaneOwner)) + emptyTail(a, want)
	return ScanBin(db.QueryRow(q, a.vals...))
}

// FindEmptyOfTypesInGroup is FindEmptyOfTypeInGroup for a SET of types: one
// statement, the set in the query for the same reason the single type is (the
// group returns its best candidate, not a list). Its reader is a no-mix loader
// whose payloads may ride several types. An empty set finds nothing, as a blank
// code does. Not counted by the level keeper, so it does not share
// EmptyOfTypeInGroupWhere; it is that WHERE with OfTypesArm in OfTypeArm's place.
func FindEmptyOfTypesInGroup(db *sql.DB, binTypeCodes []string, groupNodeID, excludeNodeID int64,
	asker reservations.DigAsker, want domain.Height) (*Bin, error) {

	if len(binTypeCodes) == 0 {
		return nil, sql.ErrNoRows
	}
	a := &emptyQueryArgs{vals: []any{binTypeCodes, groupNodeID, excludeNodeID}}
	q := nodetree.DescendantsOf(2) + " " + BinJoinQuery +
		EmptyCarrierWhereInGroup(3, 2) + OfTypesArm(1) + InGroupArm(3) + ExcludeNodeArm(3) +
		NotForeignDugArm(a.add(string(reservations.ModeDig)),
			a.add(asker.OrderID), a.add(asker.LaneOwner)) + emptyTail(a, want)
	return ScanBin(db.QueryRow(q, a.vals...))
}

// CountEmptyOfTypeInGroup counts what FindEmptyOfTypeInGroup can see, over the
// same WHERE (EmptyOfTypeInGroupWhere), so the keeper, which subtracts it from
// the group's level, cannot read the group stocked while every press pull
// queues for want of one. A level belongs to the whole group, so it excludes no
// node (0). The height is the caller's (none for a type's level,
// TopsAndBottomsOnly for the tops & bottoms row: kanban.AtLevel), appended as
// the finder appends it (HeightArm).
// PIN: TestEmptyOfTypeInGroup_CountAndFindAgree, TestEmptyFinders_CountAndFindAgreeWithAWant
func CountEmptyOfTypeInGroup(db *sql.DB, binTypeCode string, groupNodeID int64, h domain.Height) (int, error) {
	if binTypeCode == "" {
		// The finder returns ErrNoRows for a blank code rather than matching
		// everything; the count agrees by returning zero rather than the whole
		// group.
		return 0, nil
	}
	var n int
	err := db.QueryRow(
		nodetree.DescendantsOf(2)+" SELECT COUNT(*) "+BinFromClause+EmptyOfTypeInGroupWhere+HeightArm(h),
		binTypeCode, groupNodeID, 0).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count empty %s in group %d: %w", binTypeCode, groupNodeID, err)
	}
	return n, nil
}

// CountEmptyOfTypeInGroupExcludingNode is CountEmptyOfTypeInGroup with one
// node's carriers left out: the level a kanban will hold once the
// carrier a committed lift takes off that node has gone (the vacated-slot store,
// binresolver.GroupResolver.ResolveStoreVacated). EmptyOfTypeInGroupWhere itself (its
// destination and exclude arm at 0, as the count passes them), one more
// ExcludeNodeArm for the node, and the caller's height as the count appends it.
func CountEmptyOfTypeInGroupExcludingNode(db *sql.DB, binTypeCode string, groupNodeID, excludeNodeID int64, h domain.Height) (int, error) {
	if binTypeCode == "" {
		return 0, nil
	}
	var n int
	err := db.QueryRow(
		nodetree.DescendantsOf(2)+" SELECT COUNT(*) "+BinFromClause+
			EmptyOfTypeInGroupWhere+ExcludeNodeArm(4)+HeightArm(h),
		binTypeCode, groupNodeID, 0, excludeNodeID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count empty %s in group %d excluding node %d: %w", binTypeCode, groupNodeID, excludeNodeID, err)
	}
	return n, nil
}

// FindEmptyOfType returns an empty carrier of one bin type from anywhere,
// preferring the destination's zone: the typed twin of FindEmptyCompatible. The
// zone is a preference, not a restriction: plant-wide sharing keeps lines
// running, and an empty in the wrong zone is worth more than none. The zone pass
// runs first and the any-zone pass answers when it finds nothing; a ranked find
// (EmptyFence.ranked) is one statement with the zone a term of its order. The
// fence adds to the sharing: the zero EmptyFence renders neither CTE nor arm,
// and with no strict kanban an ask that fills no group hides nothing. A
// keeper's top-off is kept out of the group it fills by the fence, not the zone.
// PIN: TestFence_SharingIsTheDefault, TestFindEmptyCompatible
func FindEmptyOfType(db *sql.DB, binTypeCode, preferZone string, excludeNodeID int64,
	fence EmptyFence, asker reservations.DigAsker, want domain.Height) (*Bin, error) {

	if binTypeCode == "" {
		return nil, sql.ErrNoRows
	}
	return findEmptyTyped(db, OfTypeArm, binTypeCode, preferZone, excludeNodeID, fence, asker, want)
}

// FindEmptyOfTypes is FindEmptyOfType for a SET of types (OfTypesArm): the same
// zone preference, fence and dig exclusion, one statement per zone pass. An
// empty set finds nothing, as a blank code does. Its reader is a no-mix loader
// whose payloads may ride several types (plan.Finder.wantedEmpty).
func FindEmptyOfTypes(db *sql.DB, binTypeCodes []string, preferZone string, excludeNodeID int64,
	fence EmptyFence, asker reservations.DigAsker, want domain.Height) (*Bin, error) {

	if len(binTypeCodes) == 0 {
		return nil, sql.ErrNoRows
	}
	return findEmptyTyped(db, OfTypesArm, binTypeCodes, preferZone, excludeNodeID, fence, asker, want)
}

// findEmptyTyped is the body FindEmptyOfType and FindEmptyOfTypes share: typeArm
// renders the type narrowing against the parameter that carries typeVal.
func findEmptyTyped(db *sql.DB, typeArm func(int) string, typeVal any, preferZone string, excludeNodeID int64,
	fence EmptyFence, asker reservations.DigAsker, want domain.Height) (*Bin, error) {

	// Two parameters, not one struct: the fence is policy (config-born, keyed on
	// supports and origin) and the dig exclusion is physical contention
	// (reservation-born, keyed on order identity). A DigAsker on EmptyFence would
	// teach a reader that fences are dig-aware policy.
	build := func(withZone bool) (string, []any) {
		a := &emptyQueryArgs{}
		destP := a.add(excludeNodeID)
		where := EmptyCarrierWhereFor(destP) + typeArm(a.add(typeVal))
		if withZone {
			where += InZoneArm(a.add(preferZone))
		}
		where += ExcludeNodeArm(destP)
		cte, arms, sourcesP := fence.fenceArms(a)
		where += arms
		where += NotForeignDugArm(a.add(string(reservations.ModeDig)),
			a.add(asker.OrderID), a.add(asker.LaneOwner))
		return cte + BinJoinQuery + where + emptyTailRanked(a, want, fence.rankTerm(a, sourcesP, preferZone)), a.vals
	}

	// ONE STATEMENT FOR A RANKED FIND: its rank is the order (EmptyFence.ranked), and
	// a zone pass ahead of it would take a nearer cart over a first-ranked one.
	if preferZone != "" && !fence.ranked() {
		q, args := build(true)
		b, err := ScanBin(db.QueryRow(q, args...))
		if err == nil {
			return b, nil
		}
		// Only none-found falls through to any zone: a real error returns, or a
		// zone query that could not run would read as a zone with no carriers.
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	q, args := build(false)
	return ScanBin(db.QueryRow(q, args...))
}

// FindEmptyCompatibleInGroup is FindEmptyCompatible scoped to a node group's
// subtree, for a request that names its source group, so a retrieve_empty takes
// from the group it names and not from any compatible empty in the plant. Its
// WHERE is EmptyCarrierWhereInGroupFor (it asks for the part) plus the
// payload_bin_types rule; excludeNodeID > 0 skips that node, the destination. A
// nested group's slots are candidates, as for FindEmptyOfTypeInGroup.
// PIN: TestPin_TierToCauseMatrix
func FindEmptyCompatibleInGroup(db *sql.DB, payloadCode string, groupNodeID, excludeNodeID int64,
	asker reservations.DigAsker, want domain.Height) (*Bin, error) {

	a := &emptyQueryArgs{vals: []any{payloadCode, groupNodeID, excludeNodeID}}
	q := nodetree.DescendantsOf(2) + BinJoinQuery +
		EmptyCarrierWhereInGroupFor(3, 2, 1) + InGroupArm(3) + ExcludeNodeArm(3) +
		NotForeignDugArm(a.add(string(reservations.ModeDig)),
			a.add(asker.OrderID), a.add(asker.LaneOwner)) +
		PayloadBinTypeRuleArm("$1") + emptyTail(a, want)
	return ScanBin(db.QueryRow(q, a.vals...))
}

// FindEmptyCompatible returns an empty carrier compatible with payloadCode (the
// payload_bin_types rule, PayloadBinTypeRuleArm: a payload's rows are hard, and
// a payload with none constrains nothing), preferring preferZone as
// FindEmptyOfType does. excludeNodeID > 0 omits bins at that node: pass the
// destination (ExcludeNodeArm). An empty is a carrier with no payload code; its
// manifest is not read.
// PIN: TestFindEmptyCompatible_AdvisoryFallback_NoRules, TestFindEmptyCompatible_RulesEnforced_ExcludesIncompatibleType
// PIN: TestEmptyFinders_AnEmptyIsACarrierWithNoPayloadCode
func FindEmptyCompatible(db *sql.DB, payloadCode, preferZone string, excludeNodeID int64,
	fence EmptyFence, asker reservations.DigAsker, want domain.Height) (*Bin, error) {

	build := func(withZone bool) (string, []any) {
		a := &emptyQueryArgs{}
		// The bin-type rule names the payload by parameter; adding it first keeps
		// the position stable whether or not the zone arm follows.
		payloadP := a.add(payloadCode)
		destP := a.add(excludeNodeID)
		where := EmptyCarrierWhereFor(destP)
		if withZone {
			where += InZoneArm(a.add(preferZone))
		}
		where += ExcludeNodeArm(destP)
		cte, arms, sourcesP := fence.fenceArms(a)
		where += arms
		where += NotForeignDugArm(a.add(string(reservations.ModeDig)),
			a.add(asker.OrderID), a.add(asker.LaneOwner))
		return cte + BinJoinQuery + where +
			PayloadBinTypeRuleArm(fmt.Sprintf("$%d", payloadP)) + emptyTailRanked(a, want, fence.rankTerm(a, sourcesP, preferZone)), a.vals
	}

	if preferZone != "" && !fence.ranked() {
		q, args := build(true)
		b, err := ScanBin(db.QueryRow(q, args...))
		if err == nil {
			return b, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	q, args := build(false)
	return ScanBin(db.QueryRow(q, args...))
}

// UpdateStatus sets the status on a bin.
func UpdateStatus(db *sql.DB, binID int64, status domain.BinStatus) error {
	_, err := db.Exec(`UPDATE bins SET status=$1, updated_at=$3 WHERE id=$2`, status, binID, clock.Now().UTC())
	return err
}

// Stage marks a bin as staged with expiry tracking.
// If expiresAt is nil, the bin is staged permanently (no auto-release).
func Stage(db *sql.DB, binID int64, expiresAt *time.Time) error {
	_, err := db.Exec(`UPDATE bins SET `+helpers.StagedSetSQL+` WHERE id=$3`,
		clock.Now().UTC(), helpers.NullableTime(expiresAt), binID)
	return err
}

// ReleaseStaged turns a staged bin back to available and reports whether it
// did; a bin in any other status is left as it is. The guard is in the
// statement (helpers.StagedOnlySQL), not in a caller's earlier read, so a
// release cannot write available over a flagged or maintenance bin.
// PIN: TestReleaseStaged_OnlyReleasesStaged
func ReleaseStaged(db *sql.DB, binID int64) (released bool, err error) {
	res, err := db.Exec(`UPDATE bins SET `+helpers.AvailableSetSQL+` WHERE id=$2 AND `+helpers.StagedOnlySQL,
		clock.Now().UTC(), binID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Lock prevents automated claiming/movement of a bin.
func Lock(db *sql.DB, binID int64, actor string) error {
	res, err := db.Exec(`UPDATE bins SET locked=true, locked_by=$1, locked_at=$3, updated_at=$3 WHERE id=$2 AND locked=false`,
		actor, binID, clock.Now().UTC())
	if err != nil {
		return fmt.Errorf("lock bin: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("bin %d is already locked", binID)
	}
	return nil
}

// Unlock clears the lock on a bin.
func Unlock(db *sql.DB, binID int64) error {
	_, err := db.Exec(`UPDATE bins SET locked=false, locked_by='', locked_at=NULL, updated_at=$2 WHERE id=$1`, binID, clock.Now().UTC())
	return err
}

// MoveToTransit moves a bin to the synthetic _TRANSIT node identified by
// transitNodeID, with no generation bump: test fixtures reach it through
// store.DB.MoveBinToTransit, and a production lift is LiftToTransitTx.
// Idempotent, as a pickup retry needs: a bin already there is left unchanged and
// nil is returned, where MoveAndClearStaging errors on a same-node move. It
// leaves claimed_by and status alone (BinService.MoveToTransit says why). A
// pickup starts a new episode, so the anomaly note goes: arrival does not clear
// it, and the stranded inference keeps an episode's first note.
func MoveToTransit(db *sql.DB, binID, transitNodeID int64) error {
	_, err := db.Exec(
		`UPDATE bins SET node_id=$1, anomaly_note='', updated_at=$3 WHERE id=$2 AND (node_id IS NULL OR node_id != $1)`,
		transitNodeID, binID, clock.Now().UTC())
	return err
}

// Lift is what the lift's UPDATE left (LiftToTransitTx).
type Lift struct {
	// Moved is false when the bin was already at the transit node (a vendor
	// pickup retry): nothing was written.
	Moved bool
	// Epoch is delta_epoch as the statement left it: the cart's load, which a
	// lift does not change.
	Epoch       int64
	Count       int
	PayloadCode string
	// PlacedSeq is the placement stamp the lift's UPDATE drew
	// (bin_placement_seq), set whenever Moved.
	PlacedSeq int64
	// From is the address (LifecycleAddressSQL's) of the node the lift took
	// the carrier from, the node its recheck read, read in the lift's UPDATE:
	// where the pickup is addressed by place.
	From LifecycleAddress
}

// LiftToTransitTx is the lift, on the caller's transaction, as its first bins
// write: it locks the stations of the node the bin leaves (helpers.LockMovesTx),
// moves the bin off that node (re-checked) to transit and drops its anomaly
// note and what a release left of its quality hold. It ends no generation: delta_epoch is the cart's load (a clear, a set,
// a load or a claim changes it), and a stroke is charged by the station's log,
// not by a window a generation fences. Each lift stamps last_lift_at
// (LeftSince), draws a stamp (Lift.PlacedSeq), writes its placement and reads
// the address of the node it left (Lift.From); a retry does none of it.
// PIN: TestPlacement_ALiftAndARetireArePlacementsAtTheNodeLeft
// PIN: TestLift_EndsNoGenerationOffASeatOrStorage, TestLift_OffAGroupsChildIsASeatLiftOnlyWhereAStationPublishesIt
// PIN: TestEveryBumpIsBumpEpochRaws
// PIN: TestLift_ThePickupCarriesTheLiftsOwnStamp, TestLift_ThePickupReachesEveryStationClaimingTheSeat
func LiftToTransitTx(tx *sql.Tx, binID, transitNodeID int64, now time.Time) (Lift, error) {
	var l Lift
	// The node left, in the RETURNING: the node the recheck read ($4).
	left := `$4::bigint`
	addrDest, address := ScanLifecycleAddress()
	moves, err := helpers.LockMovesTx(tx, helpers.MoveIntent{BinID: binID, To: transitNodeID})
	if err != nil {
		return Lift{}, fmt.Errorf("lift bin %d: %w", binID, err)
	}
	from, err := moves.Rechecked(tx, binID, func(from helpers.FromNode) error {
		if from.ID == transitNodeID || !from.Found {
			return errNotMoved
		}
		return tx.QueryRow(`UPDATE bins SET node_id=$1, anomaly_note='', updated_at=$3::timestamptz,
			last_lift_at = $3::timestamptz, `+helpers.ReleasedHoldEndsSQL+`
		WHERE id=$2 AND `+helpers.NodeIsSQL("$4")+`
		RETURNING delta_epoch, uop_remaining, payload_code, nextval('bin_placement_seq'), `+LifecycleAddressAtSQL(left),
			transitNodeID, binID, now, helpers.NullNode(from.ID)).Scan(append([]any{&l.Epoch,
			&l.Count, &l.PayloadCode, &l.PlacedSeq}, addrDest...)...)
	})
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errNotMoved) {
		return Lift{}, nil
	}
	if err != nil {
		return Lift{}, fmt.Errorf("lift bin %d: %w", binID, err)
	}
	if err := helpers.WritePlacementTx(tx, moves, helpers.Placement{Seq: l.PlacedSeq, BinID: binID,
		Source: helpers.PlacedByLift, From: from.ID, To: transitNodeID}); err != nil {
		return Lift{}, err
	}
	l.Moved, l.From = true, address()
	return l, nil
}

// LeftQuery is one vacate fact to read: has Bin been lifted since Since, and
// does it no longer stand on the node named Node.
type LeftQuery struct {
	Bin   int64
	Node  string
	Since time.Time
}

// LeftSince reads the vacate fact for each query, in one statement however many
// (the floor's batch): true when the bin's last_lift_at is after Since AND the
// bin is not on Node. The first half is the lift — a ghost eviction moves a bin
// to _TRANSIT without it, so it never answers true; the second is that the bin
// has not come back — a lift then a return to the node answers false. A bin or
// node that no longer resolves answers false: an absent fact holds nothing.
// Answers align with qs.
// PIN: TestVacate_GhostEvictionDoesNotRelease, TestVacate_LiftThenReturnDoesNotRelease
func LeftSince(db *sql.DB, qs []LeftQuery) ([]bool, error) {
	if len(qs) == 0 {
		return nil, nil
	}
	ids := make([]int64, len(qs))
	names := make([]string, len(qs))
	since := make([]time.Time, len(qs))
	for i, q := range qs {
		ids[i], names[i], since[i] = q.Bin, q.Node, q.Since.UTC()
	}
	rows, err := db.Query(`SELECT q.i,
			COALESCE(b.last_lift_at > q.since AND n.id IS NOT NULL AND b.node_id IS DISTINCT FROM n.id, false)
		FROM unnest($1::bigint[], $2::text[], $3::timestamptz[]) WITH ORDINALITY AS q(bin, node, since, i)
		LEFT JOIN bins b ON b.id = q.bin
		LEFT JOIN nodes n ON n.name = q.node`, ids, names, since)
	if err != nil {
		return nil, fmt.Errorf("read vacate facts: %w", err)
	}
	defer rows.Close()
	out := make([]bool, len(qs))
	for rows.Next() {
		var (
			i    int64
			left bool
		)
		if err := rows.Scan(&i, &left); err != nil {
			return nil, fmt.Errorf("read vacate facts: %w", err)
		}
		if i >= 1 && int(i) <= len(out) {
			out[i-1] = left
		}
	}
	return out, rows.Err()
}

// TakeOffDeck moves a bin recorded on a carrier node to the transit node,
// reporting whether it was on one. A bin on any other node is left where it is,
// so a placement that got there first stands.
func TakeOffDeck(db *sql.DB, binID, transitNodeID int64) (bool, error) {
	res, err := db.Exec(`UPDATE bins b SET node_id=$2, updated_at=$3
		  FROM nodes n
		 WHERE b.id=$1 AND n.id=b.node_id AND `+CarrierNodeSQL,
		binID, transitNodeID, clock.Now().UTC())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ListOnCarrierNodes returns every bin parked on a per-robot carrier node
// (`_ROBOT:<vehicle>`), with the vehicle id its node names.
//
// The prefix IS the query. A carrier node is created lazily per robot and there
// is no separate table of them; the name carries the robot, and a LIKE on a
// short prefix over the node table is cheaper than the bookkeeping to avoid it.
func ListOnCarrierNodes(db *sql.DB) ([]*Bin, error) {
	rows, err := db.Query(BinJoinQuery + ` WHERE ` + CarrierNodeSQL + ` ORDER BY b.id`)
	if err != nil {
		return nil, fmt.Errorf("list bins on carrier nodes: %w", err)
	}
	defer rows.Close()
	return scanBins(rows)
}

// TransitBin is one bin parked at the transit node, with the order claiming it.
// RobotID and OrderStatus are blank when no order claims it — a bin an ended
// order left there.
type TransitBin struct {
	BinID       int64
	RobotID     string
	OrderStatus string
}

// ListOnTransit returns every bin parked at the synthetic transit node, claimed
// or not, with its claiming order's robot and status: a bin an order has lifted
// and still carries, and one an ended order left there. transitName is that
// node's name. One statement and only the columns the jack watch reads, because
// the robot poll runs it.
func ListOnTransit(db *sql.DB, transitName string) ([]TransitBin, error) {
	rows, err := db.Query(`
		SELECT b.id, COALESCE(o.robot_id, ''), COALESCE(o.status, '')
		  FROM bins b
		  JOIN nodes n ON n.id = b.node_id
		  LEFT JOIN orders o ON o.id = b.claimed_by
		 WHERE n.name = $1
		 ORDER BY b.id`, transitName)
	if err != nil {
		return nil, fmt.Errorf("list bins on %s: %w", transitName, err)
	}
	defer rows.Close()
	var out []TransitBin
	for rows.Next() {
		var t TransitBin
		if err := rows.Scan(&t.BinID, &t.RobotID, &t.OrderStatus); err != nil {
			return nil, fmt.Errorf("scan bin on %s: %w", transitName, err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// MarkAnomalyWithNote stamps the anomaly and records where the robot carrying
// the bin last was, so the operator gets a map pin instead of a search. COALESCE
// keeps an earlier stamp (the state is "still unresolved"), and the note is
// overwritten: a later sweep may know better. An unchanged note writes nothing,
// since a sweep re-marks a bin it still finds stranded every time it runs, and
// updated_at is the "when did this bin last do something" proxy. A cleared
// stamp is re-stamped even under the same note: ClearAnomaly and RecordCount
// clear the stamp and keep the note, so a bin stranded again the same way
// matches its old text.
// PIN: TestDeclinedBin_UnchangedNoteDoesNotTouchUpdatedAt, TestStrandedBin_ReStrandAfterAnOperatorRecoveryIsStampedAndLogged
func MarkAnomalyWithNote(db *sql.DB, binID int64, note string) error {
	now := clock.Now().UTC()
	_, err := db.Exec(`UPDATE bins SET anomaly_at=COALESCE(anomaly_at, $2), anomaly_note=$3, updated_at=$2
		WHERE id=$1 AND (anomaly_note IS DISTINCT FROM $3 OR anomaly_at IS NULL)`, binID, now, note)
	return err
}

// MarkAnomaly stamps bins.anomaly_at = now. A repeated call moves the stamp
// forward, which is harmless: the state is "still unresolved", not a moment.
func MarkAnomaly(db *sql.DB, binID int64) error {
	_, err := db.Exec(`UPDATE bins SET anomaly_at=$2, updated_at=$2 WHERE id=$1`, binID, clock.Now().UTC())
	return err
}

// ClearAnomaly clears bins.anomaly_at.
func ClearAnomaly(db *sql.DB, binID int64) error {
	_, err := db.Exec(`UPDATE bins SET anomaly_at=NULL, updated_at=$2 WHERE id=$1`, binID, clock.Now().UTC())
	return err
}

// RecoverToNode moves a bin to toNodeID and clears its anomaly stamp and note in
// one UPDATE: the persistence side of the operator's transit-anomaly recovery
// (BinService.RecoverTransitAnomaly checks the destination is physical and
// empty). The note goes with the stamp, because it says nobody knows where the
// bin is. onPlaced is the landing verb: an operator who found a carrier at a
// seat has placed it there, so the seat hears of it in this statement's
// transaction; nil tells nobody. It reads the node the bin stands at and locks
// the stations of both nodes first (helpers.LockMovesTx), re-checks that node
// in its UPDATE, and writes the placement where a station claims either node.
// PIN: TestStrandedBin_ReStrandAfterAnOperatorRecoveryIsStampedAndLogged
func RecoverToNode(db *sql.DB, binID, toNodeID int64, onPlaced helpers.OnPlaced) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	moves, err := helpers.LockMovesTx(tx, helpers.MoveIntent{BinID: binID, To: toNodeID})
	if err != nil {
		return err
	}
	placed := helpers.Placed{BinID: binID}
	from, err := moves.Rechecked(tx, binID, func(from helpers.FromNode) error {
		return helpers.ScanPlaced(tx.QueryRow(`UPDATE bins SET node_id=$1, anomaly_at=NULL, anomaly_note='', updated_at=$3
			WHERE id=$2 AND `+helpers.NodeIsSQL("$4")+` `+helpers.ArrivalReturningSQL,
			toNodeID, binID, clock.Now().UTC(), helpers.NullNode(from.ID)), &placed)
	})
	if err != nil {
		return err
	}
	placed.FromNode = from.Name
	if err := helpers.WritePlacementTx(tx, moves, helpers.Placement{Seq: placed.PlacedSeq, BinID: binID,
		Source: helpers.PlacedByRecover, From: from.ID, To: toNodeID}); err != nil {
		return err
	}
	if onPlaced != nil {
		if err := onPlaced(tx, placed); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RecordCount writes a counted UOP and the count's stamp, and clears anomaly_at
// in the same statement: the stamp asks for a count (a rebound over inventory
// sets it, RecordProducedTx; the deleted delta applier set it on a refused
// delta), so a count answers it, for every caller. It does not bump
// delta_epoch: the counting station's messages still on the wire apply on top
// of the counted number at Core, and the fence (BinService.RecordCount reads
// the station's cursors in this transaction and sends them on the
// UOPAdjustment) lets the station subtract the same windows, so both agree.
// It returns delta_epoch, the bin's node name ("" at none) and where the
// count's announcement may go (LifecycleAddressSQL), read in the same statement.
// PIN: TestRecordCount_ClearsTheAnomalyFlag, TestRecordCount_DoesNotBumpTheEpoch
func RecordCount(db RecordCountQuerier, binID int64, actualUOP int, actor string) (epoch int64, nodeName string, addr LifecycleAddress, err error) {
	addrDest, address := ScanLifecycleAddress()
	err = db.QueryRow(`UPDATE bins SET uop_remaining=$1, last_counted_at=$4, last_counted_by=$2,
		anomaly_at=NULL, updated_at=$4 WHERE id=$3
		RETURNING delta_epoch, COALESCE((SELECT n.name FROM nodes n WHERE n.id = bins.node_id), ''),
		`+LifecycleAddressSQL,
		actualUOP, actor, binID, clock.Now().UTC()).Scan(append([]any{&epoch, &nodeName}, addrDest...)...)
	return epoch, nodeName, address(), err
}

// RecordCountQuerier is the minimal interface satisfied by *sql.DB and
// *sql.Tx, so the service layer can run the count inside its transaction.
type RecordCountQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// UnconfirmManifest resets the manifest confirmation flag.
func UnconfirmManifest(db *sql.DB, binID int64) error {
	_, err := db.Exec(`UPDATE bins SET manifest_confirmed=false, updated_at=$2 WHERE id=$1`, binID, clock.Now().UTC())
	return err
}

// HasNotes reports which of binIDs carry a note a person wrote: an audit row
// whose action is "note:<type>", which store.DB.AddBinNote writes. Every
// other bin audit row is the system's record of a move, a count or a status
// change, and counting those would flag every bin that ever moved.
// PIN: TestHasNotes, TestBinsPage_NotesFlagIsAPersonsNote
func HasNotes(db *sql.DB, binIDs []int64) (map[int64]bool, error) {
	result := make(map[int64]bool)
	if len(binIDs) == 0 {
		return result, nil
	}
	placeholders := make([]string, len(binIDs))
	args := make([]any, len(binIDs))
	for i, id := range binIDs {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = id
	}
	query := fmt.Sprintf(`SELECT DISTINCT entity_id FROM audit_log WHERE entity_type='bin' AND action LIKE 'note:%%' AND entity_id IN (%s)`,
		strings.Join(placeholders, ","))
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			result[id] = true
		}
	}
	return result, rows.Err()
}

// FindPartialToFinish is the oldest-held unfinished carrier of payloadCode (its
// part set, its count above 0 and below the part's capacity) standing in any of
// the named places or under them: a refill that would fill a carrier of the part
// takes one of these to finish before a fresh empty. Oldest by when it entered
// its home (held_since), else its load, else its creation. Not a carrier
// buried in a lane, held by an order, on hold, on a line position, bare, or in
// another order's dig. sql.ErrNoRows when there is none.
func FindPartialToFinish(db *sql.DB, payloadCode string, places []string, excludeNodeID int64,
	asker reservations.DigAsker) (*Bin, error) {
	if payloadCode == "" || len(places) == 0 {
		return nil, sql.ErrNoRows
	}
	a := &emptyQueryArgs{}
	payloadP := a.add(payloadCode)
	names := make([]string, 0, len(places))
	for _, p := range places {
		names = append(names, fmt.Sprintf("$%d", a.add(p)))
	}
	excludeP := a.add(excludeNodeID)
	q := `WITH RECURSIVE places(id) AS (
			SELECT id FROM nodes WHERE name IN (` + strings.Join(names, ", ") + `)
			UNION ALL
			SELECT n2.id FROM nodes n2 JOIN places pl ON n2.parent_id = pl.id
		) ` + BinJoinQuery + `
	WHERE ` + SourceableStatusSQL + ` AND b.status <> 'staged'
	  AND ` + BinUnheldSQL + `
	  AND b.node_id IS NOT NULL
	  AND ` + BinAtLiveNodeSQL + fmt.Sprintf(`
	  AND b.payload_code = $%d
	  AND `+helpers.StockSQL("b")+`
	  AND b.uop_remaining < COALESCE((SELECT p.uop_capacity FROM payloads p WHERE p.code = b.payload_code), 0)
	  AND b.node_id IN (SELECT id FROM places)
	  AND NOT `+linePositionSQL+`
	  AND NOT bt.bare
	  AND `+helpers.BinNotOnQualityHoldSQL+`
	  AND `+liftableSQL("n"), payloadP) +
		ExcludeNodeArm(excludeP) +
		NotForeignDugArm(a.add(string(reservations.ModeDig)), a.add(asker.OrderID), a.add(asker.LaneOwner)) + `
	ORDER BY COALESCE(b.held_since, b.loaded_at, b.created_at) ASC, b.id ASC
	LIMIT 1`
	return ScanBin(db.QueryRow(q, a.vals...))
}

// LockForHold locks a bin for the bin hold: locked_by 'hold', the marker the
// unlock paths trust and a person's lock never carries. The lock IS the hold
// - BinUnclaimedSQL reads locked=false on both the SQL and Go sides, so the
// cart is unsourced from the moment it is loaded: the LOAD runs it in its own
// transaction. It is one conditional write: a cart an order claims stays the
// order's, claimed and not held, and a cart a person locked by hand stays
// theirs, never converted. A bin it leaves alone is no error.
// PIN: TestBinHold_TheHoldTakesOnlyAFreeCart
func LockForHold(db binExecer, binID int64) error {
	if _, err := db.Exec(`UPDATE bins SET locked=true, locked_by='hold', locked_at=$2, updated_at=$2
		WHERE id=$1 AND claimed_by IS NULL AND (locked=false OR locked_by='hold')`,
		binID, clock.Now().UTC()); err != nil {
		return fmt.Errorf("hold bin %d: %w", binID, err)
	}
	return nil
}

// HoldRelease is a bin an unlock took the hold lock off, with what its
// bin-update event names: where it stands and its payload.
type HoldRelease struct {
	BinID       int64
	NodeID      int64
	PayloadCode string
}

// holdReleaseReturning is the RETURNING list a hold unlock scans into a
// HoldRelease (scanHoldRelease).
const holdReleaseReturning = ` RETURNING id, COALESCE(node_id, 0), payload_code`

func scanHoldRelease(row interface{ Scan(...any) error }) (HoldRelease, error) {
	var r HoldRelease
	err := row.Scan(&r.BinID, &r.NodeID, &r.PayloadCode)
	return r, err
}

// UnlockHold clears the hold lock on a bin: the operator pushed it or its dwell
// expired. ONLY a hold lock is touched - a lock a person placed by hand stays
// until they clear it. It returns the bin when a hold came off, nil when the
// bin held none, so the caller announces only a real unlock.
func UnlockHold(db helpers.QueryRower, binID int64) (*HoldRelease, error) {
	r, err := scanHoldRelease(db.QueryRow(`UPDATE bins SET locked=false, locked_by='', locked_at=NULL, updated_at=$2
		WHERE id=$1 AND locked_by='hold'`+holdReleaseReturning, binID, clock.Now().UTC()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("push bin %d: %w", binID, err)
	}
	return &r, nil
}

// UnlockHoldTx is UnlockHold on the caller's transaction, so the hold leaves
// with the write that empties the cart (the clear) or fills it (the load's
// replace). Same rule: only a hold lock is touched.
func UnlockHoldTx(tx *sql.Tx, binID int64) error {
	_, err := tx.Exec(`UPDATE bins SET locked=false, locked_by='', locked_at=NULL, updated_at=$2
		WHERE id=$1 AND locked_by='hold'`, binID, clock.Now().UTC())
	if err != nil {
		return fmt.Errorf("clear hold bin %d: %w", binID, err)
	}
	return nil
}

// ClearHoldsForLoader unlocks the hold lock on every bin at a loader's
// windows: the toggle went off, so no cart at this loader holds anymore. It
// returns the bins it unlocked, for their bin-update events.
func ClearHoldsForLoader(db *sql.DB, loaderID int64) ([]HoldRelease, error) {
	rows, err := db.Query(`UPDATE bins SET locked=false, locked_by='', locked_at=NULL, updated_at=NOW()
		WHERE node_id IN (SELECT position_node_id FROM bin_loader_homes WHERE loader_id = $1)
		AND locked_by = 'hold'`+holdReleaseReturning, loaderID)
	if err != nil {
		return nil, fmt.Errorf("clear holds for loader %d: %w", loaderID, err)
	}
	defer rows.Close()
	var out []HoldRelease
	for rows.Next() {
		r, err := scanHoldRelease(rows)
		if err != nil {
			return nil, fmt.Errorf("clear holds for loader %d: %w", loaderID, err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ExpiredHoldLocks returns the ids of bins whose hold lock is older than
// their dwell: the timer's work list. The dwell is the loader's
// (bin_loaders.dwell_minutes), read through the home at the bin's node. A
// held cart with no home under it (moved off its window by hand, its loader
// deleted, its window re-homed) takes loaders.DefaultDwellMinutes, so no hold
// outlives a dwell. PIN: TestBinHoldTimer_AStrandedHoldTakesTheDefaultDwell
func ExpiredHoldLocks(db *sql.DB) ([]int64, error) {
	rows, err := db.Query(`SELECT b.id FROM bins b
		LEFT JOIN bin_loader_homes h ON h.position_node_id = b.node_id
		LEFT JOIN bin_loaders l ON l.id = h.loader_id
		WHERE b.locked = true AND b.locked_by = 'hold'
		  AND b.locked_at < NOW() - make_interval(mins => COALESCE(l.dwell_minutes, $1::int))`,
		loaders.DefaultDwellMinutes)
	if err != nil {
		return nil, fmt.Errorf("read expired hold locks: %w", err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
