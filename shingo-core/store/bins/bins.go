// Package bins holds bin-aggregate persistence for shingo-core.
//
// Stage 2D of the architecture plan moved bin CRUD, bin types, bin
// manifest operations, and node↔bin-type bindings out of the flat
// store/ package and into this sub-package. The outer store/ keeps
// one-line delegate methods on *store.DB; callers name bins.Bin and its
// siblings directly.
// Cross-aggregate methods (those whose return type or mutations span
// multiple aggregates) stay at the outer store/ level as composition methods.
// SetBinManifestFromTemplate was the example here and has been removed.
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
	"shingocore/store/reservations"
)

// Bin is the bin domain entity. The struct lives in shingocore/domain
// (Stage 2A); this alias keeps the bins.Bin name that every read
// helper, scan function, and Create/Update call in this package uses.
// store.Bin aliases onto this in turn, so call sites across the
// codebase compile unchanged.
type Bin = domain.Bin

// HeightArm is the height a want admits, as a WHERE arm over the candidate b
// and its type bt: domain.Height.Admits in SQL, through the carrier state's one
// SQL spelling (helpers.CarrierStateSQL). None and a stack exclude tops & bottoms,
// Layers(0) admits every empty and adds nothing, TopsAndBottomsOnly admits tops
// & bottoms alone. Every empty finder appends it through emptyTail, and every
// count of empties appends it with the height its caller passes; it is NEVER
// inside emptyCarrierWhere or EmptyOfTypeInGroupWhere, which the heights census
// (CountEmptyBinsOfTypeInGroupByTotes) shares and whose 0 bucket is the
// tops & bottoms row's resident. Binds no argument. Pinned against Admits by
// TestHeightArm_AgreesWithAdmits.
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
// not tops & bottoms. The keeper's count, and the batched census beside it
// (store.DB.ListKanbanLoop), which reads it as a column.
func noHeightSaidSQL() string {
	return helpers.CarrierStateSQL("b", "bt") + ` <> '` + string(protocol.CarrierTopsAndBottoms) + `'`
}

// emptyTail is how every empty finder ends: the height its want admits
// (HeightArm), then the ladder and today's order (preferredEmptyOrder). One
// function so no finder takes the order without the arm.
func emptyTail(a *emptyQueryArgs, want domain.Height) string {
	return emptyTailRanked(a, want, "")
}

// emptyTailRanked is emptyTail with a keeper's source rank ahead of the order
// (EmptyFence.rankTerm, blank with no sources).
func emptyTailRanked(a *emptyQueryArgs, want domain.Height, rank string) string {
	return HeightArm(want) + rankedEmptyOrder(a, want, rank)
}

// BinJoinQuery (the const below) is the SELECT prefix used by every
// bin-reading query, exported so cross-aggregate readers at the outer store/
// level (which add their own WHERE clauses) can reuse it.
// The pending_reserved_by column is populated from the reservations table so
// the PickableAt question can filter reserved bins without a separate
// round-trip. ScanBin reads it into PendingReservedBy and HasPendingReservation.
// Pending-ONLY is sufficient: a confirmed reservation coincides with a hard
// claimed_by (structural, since the one-tx claim+confirm moves them together),
// which b.claimed_by already covers — so this projector never needs to see 'confirmed'.
//
// LabelsByPayloadCode returns the labels of bins currently carrying a payload
// code, capped at limit (0 = no cap), plus the total count.
//
// It exists for the config guard on renaming or deleting a payload template.
// bins.payload_code is a bare TEXT column with no foreign key — bin_type_id two
// columns over is NOT NULL REFERENCES bin_types(id), so the database refuses to
// delete a carrier type in use, while a payload template can be renamed or
// deleted out from under every bin that names it. Those bins then resolve no
// template, the robot group degrades to the vendor default, and a 600kg robot
// becomes eligible for a full heavy bin with nothing said anywhere.
//
// Labels and not just a count because the operator has to go find them.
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

// ── THE SEAM ──────────────────────────────────────────────────────────────────
//
// The column is reservations.BinSpokenForByOrderSQL, BinSpokenForSQL answered
// with the holder's order id: the same row set every bin finder composes,
// carried across a join boundary because its consumers (the PickableAt question,
// binresolver.BinUnavailableReasonFor, and the pickers that share it) are pure
// functions over a scanned row and cannot reach the table. So this projector and
// that function are the two ends of ONE predicate, and the day the blocking
// state's meaning changes they both change with it without either being edited.
// It carries the HOLDER rather than a boolean because the question is
// owner-aware (B1): an order may pick up the bin it reserved itself, and never
// one a stranger reserved. A scalar subquery in place of the EXISTS, on the same
// row: +0 statements.
//
// node_synthetic is the bin's node's is_synthetic, off the join already here: a
// bin on a synthetic node (_TRANSIT, a robot's deck) is not AT any place, and
// PickableAt refuses it as the SQL's BinAtLiveNodeSQL does (B1). node_disabled
// is the same join's enabled, negated so a bin at no node reads as on none: the
// dedicated loader's pool reads bins off several positions in one statement and
// passes over one on a switched-off position (domain.Bin.AtDisabledNode).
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
	b.totes_on_cart, bt.totes_per_layer, b.held_since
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

// ── THE DIG EXCLUSION ───────────────────────────────────────────────────────

// NotForeignDugArm hides candidates standing in a lane a FOREIGN dig holds.
//
// ── WHY EMPTY SELECTION NEEDED THIS ─────────────────────────────────────────
//
// Empty selection was dig-blind: no asker, no dig predicate, in any of the four
// finders. AccessibleEmptyOrder ranks reachable candidates first, so a buried
// empty only wins when EVERY compatible empty is buried — and at that point
// tier 6 turns the pick into a dig rather than sending a robot to a slot it
// cannot reach. If the chosen lane is already dig-held, planBuriedReshuffle
// refuses it at IsLocked and the order parks under CauseLaneLocked.
//
// What happens next depends on THE KIND OF HOLD, which is the distinction round
// 1 spent four reviews finding:
//
//   - EXCAVATION (compound-backed): the dig claims its own target inside the
//     compound transaction, and every empty finder already excludes claimed
//     bins. The next tick cannot see that carrier and diverts by itself — the
//     park self-heals in one tick, and this arm changes nothing.
//   - §R.101 SOURCE LOCK: a mouth row held by a demand. No compound, no bin
//     claims, nothing hidden. The parked order re-picks the SAME buried empty
//     every tick and re-parks, indefinitely, while a diggable free lane sits
//     unconsidered. It is not bounded by any dig's duration because the hold is
//     not a dig that finishes.
//
// THE SOURCE LOCK IS WHAT THIS BUYS. Anyone evaluating the arm against the
// excavation case will conclude it was pointless, because there it is.
//
// ── SEVERITY, STATED ────────────────────────────────────────────────────────
//
// No plant runs lane locks yet, so the collision cannot occur in production
// today (owner, 2026-08-17). This is sim-proven future-proofing that lands with
// MG3 because the queries are open here, not because anything on a floor is
// waiting on it.
//
// ── NARROW, AND FIND-SIDE ONLY ──────────────────────────────────────────────
//
// It hides candidates in the DUG LANE and nothing else — never the whole group.
// A sibling lane in the same group stays eligible, which is the entire point:
// diverting to it is what the order should have done in the first place.
//
// The predicate is RENDERED by DigExclusionSQL, never hand-spelled, so the
// empty finders join the three existing readers of the dig-lock question rather
// than becoming a fourth answer to it. That file's account of what happens when
// the readers disagree is why this is an import and not a copy.
//
// AND IT NEVER ENTERS A COUNT. See EmptyOfTypeInGroupWhere: a count that hid a
// dug-lane resident produces a real extra order that nothing cancels, and a
// per-asker count would make the level flap with every dig, manufacturing
// phantom shortfalls that fight the dig that caused them.
//
// The hold sits on the LANE, and a candidate's lane is its node's parent — the
// same join ListChildNodesUnlocked makes from the other direction.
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

// emptyQueryArgs accumulates bind values and hands out their positions.
//
// The empty finders compose optional arms — a zone preference, a kanban-
// group fence, a dig exclusion — and each one that is absent shifts every
// placeholder after it. Hand-numbering that across two query variants per
// finder is arithmetic nobody can review, and getting it wrong binds the right
// value to the wrong clause: a query that runs, returns rows, and answers a
// different question.
//
// add returns the 1-based position of the value it just appended, which is what
// every arm renderer takes.
type emptyQueryArgs struct{ vals []any }

func (a *emptyQueryArgs) add(v any) int {
	a.vals = append(a.vals, v)
	return len(a.vals)
}

// ── THE FENCE ───────────────────────────────────────────────────────────────

// EmptyFence is what a plant-wide empty search needs to know about kanban
// : who is asking, and on whose behalf.
//
// SHARING IS THE PLANT DEFAULT. Derek's plant-wide empty sharing stays exactly
// as it is for everyone; the ONLY fenced zones are kanbans with
// kanbans.strict on. The zero EmptyFence fences nothing, which is what every
// read with no order in hand keeps getting; an order's ask says so (Asking),
// and is an outsider at every strict kanban that does not support its press.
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
	// kanban's sources, read with the episode. Non-empty is exclusive of every owned
	// cart and ranks the find (the source's order, ahead of AccessibleEmptyOrder's);
	// empty is the plant-wide predicate. A cart above another kanban's pool is owned
	// by nobody and reachable either way (FencedNodesCTE). The scoped tiers never read
	// it: only the plant-wide finders do, and only a keeper's fence carries it.
	Sources []int64
	// Asking: an order's ask is behind the find. The finder's fence always says
	// so (plan.Finder.emptyFenceFor); a read with no order in hand never does.
	// An ask is fenced with a blank ProcessNode too: one that names no press is
	// an outsider at every strict kanban, the answer it gets when it names the
	// group (nodes.GroupFencesAsker). A keeper's top-off was fenced already, by
	// the group it fills, so this changes nothing it finds.
	Asking bool
}

// Empty reports whether this fence excludes nothing, so a caller can skip
// rendering the CTE entirely rather than run a walk over an empty root set: a
// read with no order in hand. An ask is never empty, a press named or not.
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
// another kanban's cart above its pool first (A8, so a stranger goes home before a supermarket
// gives one), then the sources in rank order, or with none the asker's zone. sourcesParam is the
// parameter fenceArms named. Pins: TestKanbanSources_TheKeepersFind,
// TestKanbanPin_AStrangerGoesHomeWhateverTheFence.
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

// FencedNodesCTE renders the set of nodes this asker may not source an empty
// from, as a recursive walk over the two rules that hide a carrier.
//
// ── RULE (i): THE FENCE ─────────────────────────────────────────────────────
//
// A strict kanban's empties are RESERVED for the processes it
// supports. An outsider's plant-wide scan cannot see them. That is the whole
// point of the feature: nothing may steal from the press empty zones, and
// everyone else keeps sharing.
//
// Supported-ness is read from kanban_supports by process node NAME,
// which is what the ask carries. A group that supports nobody fences everybody,
// and that is right rather than a degenerate case — it is a group in the middle
// of being configured, and the safe reading of "I have not said who this is
// for" is "not for you".
//
// A KEEPER IS AN OUTSIDER TOO: its ask names no process, so a keeper topping up
// group A cannot see strict group B's empties by the same rule that makes a press
// an outsider at A. This holds only where B is strict; a group that is not strict
// fences nobody, keeper included. What stands above B's pool is not B's (below).
//
// ── RULE (ii): NOT FROM THE GROUP YOU ARE FILLING ───────────────────────────
//
// A top-off ask may not source a carrier already standing in the group it is
// filling. That is MG2-11, absorbed here so there is ONE spelling of "not from
// a kanban" rather than two that can drift.
//
// It is a SEPARATE RULE and not a special case of the fence, and the difference
// matters: the fence asks "are you an outsider here?" — a keeper is not, at its
// own group — while this asks "are you filling this group?". The keeper is
// exempt from rule (i) at its own group and caught by rule (ii) there anyway.
// Net effect: the keeper sources from anywhere but its own group, the strict ones
// and rule (iii)'s, and a supported press reaches its own group through the
// supports list.
//
// The measured consequence of not having rule (ii): a six-position group
// standing at 2 of a level of 4 dispatched both its top-off asks against its
// OWN remaining carriers, moving them from one of its positions to another. The
// claims then dropped `resident`, which re-opened the gap, which asked again —
// the group shuffled itself and never reached its level.
//
// APPLIED WITHOUT REGARD TO strict, unlike rule (i). Filling a group
// from itself is a null trip whether or not anybody has fenced it.
//
// ── RULE (iii): NO RAID BETWEEN LINESIDE KANBANS ────────────────────────────
//
// A keeper's ask does not take from another kanban that has supports: those
// empties stand there for the process they serve, and two lineside kanbans short
// at once would trade carts. One arm, so the plant-wide scan and a sources entry
// answer alike; a source that names one is warned of at its save and yields
// nothing here but what stands above its pool. Only a keeper's ask carries an
// origin group, so everyone else reads this arm as empty. Pin:
// TestKanbanSources_NoLinesideRaid.
//
// ── OWNED, AND OWNED BY NOBODY ──────────────────────────────────────────────
//
// SOURCES AND STRICT FENCE A KANBAN'S OWNED CARTS. A CART ABOVE A KANBAN'S POOL IS
// OWNED BY NOBODY, AND ANY DEFICIT ASK REACHES IT, RANKED FIRST. One standing in a
// kanban whose loop holds more of its family than its pool is a stranger there, and
// the only way it goes home with no ledger is another keeper's deficit taking it: so
// rules (i) and (iii) and an asker's sources all let it through (NotFencedArm,
// fenceArms), and EmptyFence.rankTerm takes it ahead of anything else. A kanban
// never gives a cart it owns: at or below its pool nothing of it is above. Its own
// slots only, never a line position. Only a declared pool can be above: with no row
// the kanban's pool is its minimum and nothing here reads it. Pins:
// TestKanbanPin_AStrangerGoesHomeWhateverTheFence, TestKanbanSources_TheKeepersFind.
//
// ABOVE IS COUNTED BY THE LOOP READ'S OWN RULE: above_pool renders KanbanLoopCTEs,
// so a cart a live order is bringing into a kanban's loop is the loop's wherever it
// is. Counted by place alone, a kanban with two of its carts on robots read at its
// pool while two above it, its stranger was not a candidate, and the asker took a
// supermarket's (R6 ended at 11 of 10: TestKanbanPin_R6WithKsCartsOnRobots). It is
// the loop's found less a cart on a robot with no live order, which can only make
// above smaller.
//
// ── WHY A NODE SET AND NOT A PER-ROW TEST ───────────────────────────────────
//
// The question is "does this carrier sit under a fenced group", which is an
// ancestor walk from each candidate — a correlated recursion per row. Inverting
// it into one descendant walk from the fenced ROOTS computes the same set once,
// and closes NESTING by construction: a group inside a fenced group is in the
// subtree, so membership-in-any-kanban-ancestor is what the walk already
// answers.
//
// processParam, originParam and kindParam are the 1-based positional parameters
// that will carry EmptyFence.Args().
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
	) `, helpers.StrictFencesSQL(fmt.Sprintf("$%d", processParam)), originParam, KanbanLoopCTEs(kindParam))
}

// NotFencedArm keeps a candidate out of the fenced set, but for a cart above its kanban's pool
// on that kanban's own slot. Assumes FencedNodesCTE's CTEs are in scope, and bt the cart's type.
//
// FIND-SIDE ONLY, and that is a standing ruling rather than an oversight. See
// EmptyOfTypeInGroupWhere for why no fence, no dig arm and no asker may ever
// enter a count.
func NotFencedArm() string {
	return `
	  AND (b.node_id NOT IN (SELECT id FROM fenced)
	       OR ` + abovePoolCartSQL() + `)`
}

// abovePoolCartSQL is true for a cart b (type bt) on a slot of a kanban whose loop holds more of
// its family than its pool. One spelling for the arm that admits it and the order that takes it
// first. Assumes FencedNodesCTE's CTEs are in scope.
func abovePoolCartSQL() string {
	return `EXISTS (SELECT 1 FROM above_pool ap JOIN nodes an ON an.parent_id = ap.kanban
	                   WHERE an.id = b.node_id AND ap.family_id = bt.family_id)`
}

// ── THE EMPTY-CARRIER FRAGMENT FAMILY ───────────────────────────────────────
//
// Four empty finders carried four hand-written copies of the same predicate,
// differing only in which arms they added. Round 1's census kept every TIER —
// they differ in kind, and a single parameterized finder could express at most
// two of six — but named the one consolidation that IS earned as sitting a
// level down: the WHERE bodies, not the tiers.
//
// WHAT MAKES A CARRIER AN EMPTY, in one place. Every clause below is in every
// one of the four queries today, character for character; the copies were
// identical, which is exactly why nobody noticed they were copies.
//
// THE ARMS ARE FUNCTIONS OF A PARAMETER INDEX, not strings a caller splices.
// Each finder numbers its placeholders differently, so an arm has to be told
// which position it occupies — and taking an int rather than a string means a
// caller cannot put anything into the SQL but a positional placeholder. That is
// nodetree's rule, for nodetree's reason.
//
// WHAT IS NOT HERE, DELIBERATELY: the ordering. preferredEmptyOrder (today's
// AccessibleEmptyOrder when no height is wanted) stays a
// separate trailing fragment each finder appends for itself, because it is a
// different kind of thing — the WHERE says which carriers are eligible, the
// ORDER BY says which eligible one costs least to grab. Consolidating them
// together would let a future arm silently change the ranking.

// EmptyCarrierWhere is the core: an unclaimed, unlocked, unstaged, payload-less
// carrier standing at an enabled physical node, with nothing pending against it.
//
// Each exclusion is here because sourcing excludes it, and any count over the
// same population must agree:
//   - staged and pending-reservation carriers are spoken for;
//   - claimed and locked ones likewise;
//   - synthetic and disabled nodes hold nothing anybody can act on;
//   - anything carrying a payload has left the empty population entirely;
//   - a carrier standing on a CELL'S OWN POSITION is that cell's working stock;
//   - a carrier standing on a LIVE LOADER'S OWN POSITION (a window or a home)
//     belongs to that loader;
//   - a carrier of a BARE bin type holds no container, wherever it stands.
//
// ── THE LAST ONE COST A WHOLE PLANT, AND IT IS THE SUBTLE ONE ─────────────
//
// A sequential A/B press keeps a fresh EMPTY on its parked side, ready for the
// next flip. That carrier is unclaimed, unlocked, unstaged, carries no payload
// and stands at an enabled physical node — so it matched every clause above and
// the plant-wide empty scan happily harvested it.
//
// MEASURED, 2026-08-30 demo.yaml:
//
//	order 144  retrieve_empty  PLN_004 -> PEB_003   confirmed
//
// PLN_004 is PRESS-2's parked side. Nothing ever delivered to it again — the
// sequential backfill targets claim.CoreNodeName and only the ACTIVE side
// carries the claim the backfill is built from — so the cell could never flip
// again, and it deadlocked the first time the active side filled:
//
//	PLN_004 empty  ->  "A/B cutover rejected: PLN_004 has no bin on it"
//	no flip        ->  "the line is pulling from PLN_003; flip to PLN_004 first"
//	no evac        ->  PLN_003 stays full, its robot pinned
//	no place       ->  "HOLDING at PLN_003", a second robot pinned
//
// Three robots and the whole PANEL-B chain behind them.
//
// The rule is one sentence: A CARRIER ON A CELL'S OWN POSITION BELONGS TO THAT
// CELL. It is not free inventory, and the cell's own orders are how it leaves —
// a complex leg naming that node in a `pickup` step, never this scan. The same
// reasoning covers a cell's consume position holding a just-emptied carrier.
//
// A plant whose claims have not synced has an empty style_claims table and this
// arm excludes nothing, which is the pre-existing behaviour.
//
// A PRESS-INDEX CELL'S PAIRED POSITION IS ITS OWN TOO. Its claim names the
// head in core_node_name and the back position only in paired_core_node, so
// the arm reads both. The empty on an index
// position is what the swap's index leg lifts; a 2026-10-04 sim lost it to the
// empties group's level keeper while the swap waited for its keep-staged spare,
// and the pair could never reserve again
// (TestEmptyScan_SkipsAPressCellsPairedPositions).
//
// ── AND THE SAME SENTENCE FOR LOADERS, WHICH style_claims NEVER HOLDS ─────
//
// The cell arm reads style_claims, and the Edge publisher skips loader claims,
// so a loader's windows and homes were never covered by it. An empty an L1
// drops at a loader window for the operator to fill lands `available` (the
// window is in bin_loader_homes, so arrival does not stage it), the arrival
// releases the order's claim, and until the operator loads it any plant-wide
// empty request could drive off with it. The last arm closes that: a carrier on
// a LIVE loader's own position belongs to that loader
// (TestEmptyScan_SkipsALiveLoadersOwnPosition). An archived loader owns nothing.
//
// The loader still reaches its own carriers: a dedicated loader's pool is read
// in Go by the finder's pool tier, and a move naming the node lists that node
// directly, neither through this predicate
// (TestFinderPin_LoaderPoolFillTakesAnEmptyOnItsOwnHome,
// TestFinderPin_MoveTakesTheEmptyOnALoaderWindow).
//
// COST, and why it is NOT IN. The set of live loader positions does not depend
// on the bin, so it is written uncorrelated and Postgres hashes it once into the
// bins scan's filter (a hashed SubPlan). The correlated NOT EXISTS spelling
// planned as a nested-loop anti-join that re-ran the homes-loaders join per
// candidate; on the D5 synthetic fixture (500 bins, 48 homes) the plant-wide
// empty finder's median went from about 3.0 ms to 1.8 ms with it.
//
// NOT IN IS ONLY SAFE BECAUSE OF TWO FACTS, both checked when it was chosen:
// bin_loader_homes.position_node_id is NOT NULL (a NULL in the list would make
// NOT IN exclude every carrier), and `b.node_id IS NOT NULL` is an earlier
// clause of this same WHERE (a NULL on the left makes NOT IN exclude the row,
// where NOT EXISTS would keep it). Measured equal to the NOT EXISTS form over
// the whole population, including carriers with no node.
//
// ── A BARE CARRIER IS NOBODY'S EMPTY ──────────────────────────────────────
//
// A bare bin type is the marker the first stage of a two-stage unloader stamps
// on the cart it leaves behind (bin_types.bare_of names the cart's real type):
// the cart holds no container, so no empty finder composing this predicate
// hands it out — on a plain node, a group slot or a window alike, including on
// the way from stage 1 to stage 2 (TestEmptyScan_NeverOffersABareCarrier). It
// leaves the marker when stage 2's SEND ON stamps its carrier back. Every move
// that carries a bare cart names it — the stage-1 U2, Core's core-s2- pull
// (dispatch.PullStage2), the stage-2 U2 — so none of them reads this
// predicate.
//
// Two Go-side pickers never composed it and carry the rule themselves: the
// complex allocator's binresolver.EmptyBinsOnly (TestTier4_NeverOffersABareCart) and the
// dedicated-loader pool's binsource.RejectReason
// (TestDedicatedPool_NeverDrawsABareCart). Those three pins are the whole of
// the claim; a new empty reader that neither composes this nor carries the rule
// is not covered by it.
//
// COST: a filter on the bin_types row the join already reads; no new join.
//
// It opens the WHERE. Arms append to it; nothing composes in front of it.
//
// This spelling names no requester, so it excludes EVERY live loader position.
// A finder that knows the node it is delivering to composes EmptyCarrierWhereFor
// instead, which hands a dedicated loader's homes their own buffers back.
//
// QUALITY HOLD IS SOURCING-EXCLUDED HERE, at the one fragment every empty
// finder composes: a bin carrying the operator's quality-hold marker waits
// for its containment move, and "waiting" must not read as "available" — the
// marker is what keeps the bin out of the ordinary flow (v134). Occupancy
// and inventory reads compose their own WHERE and still see held bins: the
// bin physically occupies its spot either way.
var EmptyCarrierWhere = emptyCarrierWhere("NULL", "NULL", "NULL")

// EmptyCarrierWhereFor is EmptyCarrierWhere asked on behalf of the delivery node
// in parameter destParam (0 = no destination, which exempts nothing).
//
// ── A HOME DRAWS FROM ITS OWN LOADER'S BUFFERS ────────────────────────────────
//
// A dedicated loader's buffer slots hold the empties its homes are refilled
// from, and its inbound source is usually a group whose SUBTREE holds those
// slots: the empty search below walks descendants, not direct children.
// Springfield's "Supermarket Dedicated Locations" is exactly that: every SMN
// slot is one of its homes or buffers and it sources from AMR Supermarket.
// (This used to say the group the slots "stand in", which reads as parentage.
// It is not the same fact: whether a slot's IMMEDIATE parent is an NGRP or LANE
// decides whether a drop there is a storage slot (dispatch.storageDropoffOf),
// and loader 7's are not — on 2026-09-28 a return dispatched onto SMN_023 while
// a bin stood there, which the final-drop gate refuses for a storage slot.) The
// refill is a retrieve_empty whose SOURCE is the group and whose DELIVERY is the
// home, so it never reaches the loader-pool tier (keyed on the source node) and
// lands here. When the loader arm excluded every loader position, the group had
// nothing left in it and every supermarket refill queued "Waiting for an empty
// bin" beside empties on its own buffers (SPR 2026-09-24).
//
// So the exemption is narrow: a BUFFER of the loader that owns the destination.
// Another loader's homes and buffers stay off-limits, and so do the requesting
// loader's own other homes — an empty on a home is waiting to be loaded there.
//
// ── EXCEPT A HOME WHOSE CLEAR IS RUNNING ──────────────────────────────────────
//
// A home's clear (dispatch/clear_home.go) declares the carrier on the home
// empty because the partial is coming to take its place: that empty is NOT
// waiting to be loaded there, and any empty pull may take it. Keyed on the
// clear's parent row (helpers.LiveClearOnNodeSQL), never on payload; one EXISTS
// per loader position, on idx_orders_delivery_node. It is closed by state, not
// by a flag: the clear holds the empty itself when it moves it (a soft hold the
// unheld clause above refuses), a pull that takes it holds it, and an ended
// clear has no live parent. Only while nobody holds it — the state the clear's
// re-run is keyed on — is it open outside the clear's own door.
func EmptyCarrierWhereFor(destParam int) string {
	return emptyCarrierWhere(fmt.Sprintf("$%d", destParam), "NULL", "NULL")
}

// EmptyCarrierWhereInGroup is EmptyCarrierWhereFor asked by a request that
// names its source group in parameter groupParam: the in-group finders and
// the level keeper's count, which pass the same group so the two agree.
//
// ── A PULLED-DIRECTLY STAGE 2'S CARTS ARE ITS GROUP'S EMPTIES ─────────────────
//
// A finished cart on a window of a two-stage unloader's stage 2 set "pulled
// directly by the process" waits there for a line to take it, and Core made
// those windows a group for the line to name (service/loader_two_stage.go).
// So the loader arm lets a home of such a stage 2 through when, and only
// when, its window stands in the requested group (exact parentage, the
// group Core made). A request naming no group, or another one, sees the
// window as a live loader home and takes nothing; a bare cart is still
// nobody's empty. The arm is uncorrelated: the window set is read once per
// query, and with no group it is empty.
func EmptyCarrierWhereInGroup(destParam, groupParam int) string {
	return emptyCarrierWhere(fmt.Sprintf("$%d", destParam), fmt.Sprintf("$%d", groupParam), "NULL")
}

// EmptyCarrierWhereInGroupFor is EmptyCarrierWhereInGroup asked for a part (the
// payload in parameter partParam): the in-group finder that names the part it
// fills (FindEmptyCompatibleInGroup).
//
// ── A HOME OF THE PART, STANDING IN THE GROUP ASKED, IS THE GROUP'S EMPTY ────
//
// The loader arm keeps every live loader position's empty out because an empty
// on a home is waiting to be loaded there, and that holds while the home is
// asked about by no one. A request that names the group a dedicated loader's
// home stands in (exact parentage, the group a loader's positions are made
// into) and asks for an empty of the part pinned there is asking for exactly
// that empty: a produce line drawing the empty its own part's home holds, as
// it draws it when it names the home (a named source is taken as it stands).
// Before this arm a produce line naming the loader's group parked for good on
// ngrp-resolve beside those empties (lane m-partner7's group-home-staging
// produce vector, 12 of 15 legs; brief M's eighth answers, F-42). Only the
// home of the part asked for: another part's home, and every buffer of a
// loader other than the destination's, stays the loader's. No home stands in a
// group at either plant (2026-11-29), so nothing there moves.
func EmptyCarrierWhereInGroupFor(destParam, groupParam, partParam int) string {
	return emptyCarrierWhere(fmt.Sprintf("$%d", destParam), fmt.Sprintf("$%d", groupParam), fmt.Sprintf("$%d", partParam))
}

// linePositionSQL is true when the node aliased n is a claim's own position:
// its line or paired node. A carrier there belongs to that cell
// (the rule above).
const linePositionSQL = `EXISTS (SELECT 1 FROM style_claims sc
	                  WHERE n.name IN (sc.core_node_name, sc.paired_core_node))`

// IsLinePosition reports whether nodeName is a claim's own position, by the
// predicate the empty scan and the partial fetch exclude a carrier with.
func IsLinePosition(db *sql.DB, nodeName string) (bool, error) {
	var is bool
	err := db.QueryRow(`SELECT `+linePositionSQL+` FROM (SELECT $1::text AS name) n`, nodeName).Scan(&is)
	return is, err
}

// A level is of EMPTIES: this WHERE is one of the five fragments a kanban of fulls would widen.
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

// OfTypeArm narrows to ONE carrier type, matched on CODE.
//
// On code and not on bin_type_id, because that is what keeps the readers
// honest: the level keeper holds a code (it comes out of the episode key, which
// carries the code so a log line and a restore are both readable) and the
// finders have always matched on code. An id-keyed arm would be equivalent and
// would be a SECOND SPELLING of "of this type".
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

// InGroupArm narrows to carriers standing inside a group's subtree, or on a
// home of the destination's own loader (the node id in parameter destParam)
// whose clear is running.
//
// Assumes a `descendants(id)` CTE is in scope — compose nodetree.DescendantsOf
// for it, which is SELF-EXCLUDED: a group node is synthetic and holds no
// carriers, so its own id in the set changes nothing today and would mean
// something different the day one does.
//
// ── A CLEARED HOME IS ITS OWN LOADER'S, WHEREVER IT STANDS ───────────────────
//
// A home's clear (dispatch/clear_home.go) declares the carrier on the home
// empty and offers it to the loader's waiting pulls first. The loader's own
// pulls — the replenishment loop's ask for another home, an operator's
// request there — source from the loader's inbound group, and a plant may keep
// the homes outside that group's subtree (the market holds the empties, the
// homes stand at the loader). The subtree alone then hides the one carrier
// the clear exists to hand them. So the arm admits, beside the subtree, the
// homes of the loader that owns the destination on which a clear is live
// (helpers.LiveClearOnNodeSQL, the key the loader arm's exemption uses). No
// other loader's homes, no buffer outside the group, and nothing at all when
// no clear runs; a destination that is no loader position (the count passes
// 0) adds nothing. The rest of the WHERE still judges the carrier (unheld,
// empty, the type), so the clear's own soft hold on its empty's move, or a
// pull that took it, closes it as it does the exemption.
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

// ExcludeNodeArm drops one node — the destination, so a retrieve cannot source
// from the place it is delivering to. Zero excludes nothing.
func ExcludeNodeArm(nodeParam int) string {
	return fmt.Sprintf(`
	  AND ($%d = 0 OR b.node_id != $%d)`, nodeParam, nodeParam)
}

// EmptyOfTypeInGroupWhere is the predicate for "an unclaimed empty carrier of
// ONE type, standing at an enabled physical node inside a group".
//
// ONE SPELLING, TWO READERS, BY CONSTRUCTION — FindEmptyOfTypeInGroup and
// CountEmptyOfTypeInGroup both interpolate this exact string, so the level
// keeper cannot count six carriers the press finder cannot see. That failure is
// not hypothetical: it is the "buffer slots not sourced" shape at a new grain,
// and it arrives silently because both halves look correct in isolation. Round 1
// asked for the count to be built from the finder's own WHERE for exactly this
// reason; sharing the text is the only version of that promise a reader can
// check.
//
// WHAT IT DELIBERATELY EXCLUDES, each because the finder excludes it and the
// count must agree:
//   - staged bins and pending-reservation bins — spoken for, invisible to
//     sourcing, and therefore not part of a level that exists to be sourced FROM;
//   - claimed and locked bins, for the same reason;
//   - synthetic and disabled nodes — a carrier parked on a disabled position is
//     not on hand in any sense the keeper can act on;
//   - anything carrying a payload. A kanban level counts EMPTIES. A carrier
//     that gained a payload while resident has left the level, which is stated
//     policy (design §2.3: strict hides empties only) rather than an oversight.
//
// Placeholders: $1 = bin type CODE, $2 = group node id, $3 = node id to exclude
// (0 = exclude nothing). It assumes a `descendants(id)` CTE is in scope —
// compose nodetree.DescendantsOf($2), which is SELF-EXCLUDED: a group node is
// synthetic and holds no carriers, and its own id in the set would change
// nothing today and mean something different the day one does.
//
// COMPOSED FROM THE FAMILY AS OF MG3-1, and the identity is unchanged: same
// name, same clauses, same semantics, still interpolated verbatim by BOTH
// readers. Only the definition moved — from a hand-written body to
// EmptyCarrierWhere plus three arms — so the finder and the count still share
// one string by construction rather than by agreement.
//
// NO STRICT ARM AND NO DIG ARM EVER ENTER IT. That is a standing ruling, and
// the reasons are asymmetric in duration. A find/count divergence under a live
// dig is transient and self-heals; a COUNT that hides a dug-lane resident
// produces a real extra order that nothing ever cancels — permanent overfill,
// the 241 shape arriving through the count. And a per-asker count would make
// the level bounce with every dig, manufacturing phantom shortfalls that fight
// the dig that caused them. The level is PHYSICAL: how many carriers are
// standing there, not how many this particular asker may take.
//
// A var rather than a const now, since it is composed at init.
// AccessibleEmptyOrder set that precedent for the same reason.
//
// THE TYPE IS MATCHED ON CODE, not on bin_type_id, and that is what keeps the
// two readers honest. The keeper holds a code (it comes out of the episode key,
// which carries the code so a log line and a restore are both readable); the
// finder has always matched on code. An id-keyed count would be equivalent and
// would be a SECOND SPELLING of "of this type" — precisely the thing this
// fragment exists to prevent.
//
// The loader arm and the group arm read the same $3 as the exclude arm: the
// finder passes its destination, so a dedicated home sees its own loader's
// buffers (EmptyCarrierWhereFor) and a cleared home of its loader
// (InGroupArm); the count passes 0 and so counts neither as group stock,
// which is the level a keeper should fill against.
var EmptyOfTypeInGroupWhere = EmptyCarrierWhereInGroup(3, 2) +
	OfTypeArm(1) + InGroupArm(3) + ExcludeNodeArm(3)

// SourceableStatusSQL is the SQL twin of domain.BinStatus.Sourceable: the set of
// statuses a bin may be picked up from. One rule in two languages —
// TestSourceableStatus_GoSQLAgree evaluates every enum constant plus an off-spec
// value against both and fails if they part, so adding a status forces both sides
// to be updated together.
//
// ALLOW-LIST for the same reason the Go side is: the status column carries no
// CHECK constraint, so a value outside the enum is representable and must not be
// sourceable by default.
//
// A reader that must be STRICTER composes on top of this rather than restating the
// whole rule — the full-source and empty-source queries additionally exclude
// 'staged' so a plant-wide scan cannot take a bin an operator is working at:
//
//	SourceableStatusSQL + ` AND b.status <> 'staged'`
//
// The sourcing predicate is defined once, in store/internal/helpers — the one
// package every store aggregate may import (depguard's store-sub-pkg-isolation
// bars store/sourceability from reaching store/bins, and Go's internal rule
// bars service/ from reaching store/internal). These are that definition's
// names for callers outside store/, not second copies: the SQL text exists in
// exactly one place. See helpers/bin_sourceable.go for the rule and the
// 2026-09-14 rulings behind it.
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

// AccessibleEmptyOrder ranks compatible empty-bin candidates by least-work-to-
// grab and is the trailing ORDER BY / LIMIT for every empty-source query.
//
// Empties are fungible — which physical empty fills an order doesn't matter, so
// the planner should grab the one that costs the least to extract:
//  1. accessible slots first — nodes.ReachableSQL, the one definition of "no
//     occupied slot sits strictly shallower in the same lane". This used to be
//     an inline copy annotated "mirrors nodes.IsSlotAccessible exactly", which
//     is the kind of claim a comment cannot keep;
//  2. then shallowest depth — a lane-mouth empty beats one a row deeper;
//  3. then bin id — a stable tiebreak.
//
// Before 2026-06-13 these queries ordered by bin id alone (lane-blind FIFO), so
// the planner routinely picked a buried empty and then reactively reshuffled the
// bins on top of it — the post-find buried check in source_finder.go's tier 6,
// which routes to planBuriedReshuffleAtIntake. (This cited planning_service.go
// until 2026-08-04; the check moved onto the finder and the citation did not.)
// Ordering accessibility first means an accessible empty is always preferred and
// a reshuffle happens only when EVERY compatible empty is buried — the lane mouth
// is emptied before anything gets dug out. The reshuffle path stays as the
// last-resort fallback; it is no longer the common case.
//
// The accessibility subquery is uncorrelated to query params (it references the
// candidate's own node columns), so it does not shift caller placeholder numbers.
//
// The two escape hatches ahead of it are kept verbatim. ReachableSQL already
// answers true for a slot with no parent (the correlation yields no rows) and
// for one with no depth (its own IS NOT NULL guard), so they are redundant —
// but this is the only spelling that carried them in SQL rather than in Go, and
// deleting them here would make a reader hunt for where the null cases went.
//
// A var rather than a const, since it is composed at init. The finders reach it
// through preferredEmptyOrder, which returns it unchanged when no height is
// wanted. Its text is pinned by TestAccessibleEmptyOrder_TextUnchanged.
var AccessibleEmptyOrder = `
	ORDER BY ` + accessibleEmptyTerms + `
	LIMIT 1`

// accessibleEmptyTerms are AccessibleEmptyOrder's sort keys, which
// preferredEmptyOrder ranks behind a height.
var accessibleEmptyTerms = `(n.parent_id IS NULL OR n.depth IS NULL OR ` + helpers.ReachableSQL("n") + `) DESC,
	         COALESCE(n.depth, 0) ASC,
	         b.id ASC`

// preferredEmptyOrder is the ORDER BY every empty finder appends. want is the
// height wanted, in layers of totes; it is compared in totes against each
// candidate's own type (the layers × bt.totes_per_layer).
//
// The ladder, ahead of today's terms:
//  1. a known count before an unknown one: a cart with no count, or whose type
//     says no totes per layer, cannot be compared and goes last;
//  2. at least the want before fewer;
//  3. nearest first: the exact height, then the shortest taller, then the
//     tallest shorter.
//
// It ranks and never filters by itself: what a want excludes is HeightArm's,
// appended before it by emptyTail, and a count with the same height over the
// same WHERE agrees with the finder. Inside a zone pass the
// height ranks; the passes are the finder's own and do not move. With no height
// said (the zero Height) it is AccessibleEmptyOrder, byte for byte, and binds no
// argument.
//
// THE LADDER HAS A GO TWIN, because SQL cannot compose a Go comparator: a
// dedicated loader's pool ranks its empties in Go (dispatch/binsource rank,
// the three terms above in this order), and the two are held equal by one
// agreement table, TestHeightLadder_ThePoolAgreesWithTheFinders. A rung
// changed here is changed there.
//
// Pins: TestPreferredEmptyOrder_NoWantIsToday, TestEmptyFinders_HeightLadder,
// TestEmptyFinders_OnlyShorterOrUnknownStillFound,
// TestEmptyFinders_CountAndFindAgreeWithAWant.
func preferredEmptyOrder(a *emptyQueryArgs, want domain.Height) string {
	return rankedEmptyOrder(a, want, "")
}

// rankedEmptyOrder is preferredEmptyOrder with a sort term ahead of everything
// (EmptyFence.rankTerm), which only a keeper's find with sources has. Pin:
// TestKanbanSources_TheKeepersFind.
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
		&reservedBy, &b.QualityHold, &b.AtSyntheticNode, &b.AtDisabledNode, &b.TotesOnCart, &b.TotesPerLayer, &b.HeldSince)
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

// Create inserts a new bin row and sets b.ID on success.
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

// Update is the bin edit, on the caller's transaction: it writes the fields
// the edit names and nothing else. A nil pointer leaves its column alone. The
// caller writes the ledger rows from the Edited it returns, in the same
// transaction (store.UpdateBin).
//
// NOT node_id AND NOT status. This wrote both from a *Bin the caller had read at
// some earlier moment, so a door-write that landed between that read and this
// save — an arrival moving the bin, a flag, a release — was overwritten with the
// stale values. Where a bin is has one writer (PlaceBinTx and the move doors);
// its status has its doors (UpdateStatus, Stage, ReleaseStaged, Retire). An
// edit of a label is not one of them.
//
// A RE-TYPE RE-DERIVES THE FINDING. undeclared_carrier_at is a statement about
// the pair (payload, carrier type), and every other writer of either half keeps
// it true in its own statement (the produce door, the clear, the payload rule's
// edit). Judged against the NEW type; COALESCE keeps the first stamp, and a
// carrier with no payload holds nothing to judge. Pin:
// TestBinEdit_ReTypeOfALoadedBinRecomputesUndeclaredCarrier.
//
// A RE-TYPE BLANKS THE COUNT OF TOTES, whatever the same edit sends: the count
// is read against the type's totes per layer, and the new type's is another
// number. Otherwise totes sets it. Pin: TestBinEdit_TotesOnCart.
//
// The row is read and locked first when the edit names a type or a count, for
// the from values the ledger records; the Bins page's edit always names the
// type, so that read is the one it always paid.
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

// Retire marks a bin retired and vacates its node assignment in a
// single atomic UPDATE. This is the operator-driven path that replaces
// the old "Delete Bin" admin action — pre-Round-3 the admin Delete
// button issued a DELETE which raised FK violations on any bin with
// history (claimed_by, order rows, audit entries), stranding operators
// who wanted to retire a physically out-of-service carrier.
//
// Setting node_id=NULL excludes the bin from operational readers
// (CountByAllNodes, NodeTileStates, ListByNode all filter
// status != 'retired' OR scope to node_id matches, and node_id=NULL
// satisfies neither). Audit/admin views that need retired bins can
// query via List + status filter.
//
// Idempotent: a second call on an already-retired bin is a successful
// no-op (the row stays status='retired', node_id=NULL).
func Retire(db *sql.DB, id int64) error {
	_, err := db.Exec(`UPDATE bins SET status='retired', node_id=NULL, updated_at=$2 WHERE id=$1`, id, clock.Now().UTC())
	return err
}

// Get fetches a bin by ID with its joined bin_type code and node name.
func Get(db *sql.DB, id int64) (*Bin, error) {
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

// ListByNode returns all non-retired bins at a node ordered by ID descending.
// Retired bins are excluded so operational consumers (node-bins telemetry,
// occupancy checks, swap-vs-move decision) don't see a retired carrier as
// occupying its old node. Audit/admin views that need retired bins should
// query via List + status filter instead. This is a hedge until retirement
// vacates the operational node entirely (RETIRED_HOLD migration — see
// SHINGO_TODO.md).
func ListByNode(db *sql.DB, nodeID int64) ([]*Bin, error) {
	rows, err := db.Query(fmt.Sprintf(`%s WHERE b.node_id=$1 AND b.status != 'retired' ORDER BY b.id DESC`, BinJoinQuery), nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBins(rows)
}

// ListByNodes returns every non-retired bin across the given nodes in ONE query —
// the batched form of ListByNode for the dedicated-loader pool gather (one read
// instead of N per-member reads on the hot retrieve path). Same retired-bin
// exclusion + id-desc order. (pgx stdlib has no native []int64 array param, so the
// IN-list is built with explicit placeholders, as elsewhere in this file.)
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
	query := fmt.Sprintf(`%s WHERE b.node_id IN (%s) AND b.status != 'retired' ORDER BY b.id DESC`,
		BinJoinQuery, strings.Join(placeholders, ","))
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

// ListByClaim returns all non-retired bins claimed by the given order.
// Used by HandleOrderRelease's fallback when the order carries no cart — the
// claim is the canonical "this order's bin(s)" pointer regardless of
// where the bin physically sits, which is critical under transit
// semantics where node_id may be _TRANSIT instead of the original
// source. Multi-bin complex orders return multiple rows in step order.
func ListByClaim(db *sql.DB, orderID int64) ([]*Bin, error) {
	rows, err := db.Query(fmt.Sprintf(`%s WHERE b.claimed_by=$1 AND b.status != 'retired' ORDER BY b.id`, BinJoinQuery), orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBins(rows)
}

// ListAnomalousTransitBins returns bins parked on a SYNTHETIC node with no live
// order claim. This is the binary anomaly signal under bin-transit-state Phase 5
// — a bin that is not anywhere physical and that no order owns, so it needs
// operator recovery to be reassigned to a real node.
//
// Filters claimed_by IS NULL because a healthy in-flight bin has
// claimed_by set to its order (only the failure path clears the
// claim).
//
// The name is now narrower than what it returns — _TRANSIT is the commonest of
// these, not the only one. It is left alone here rather than renamed across its
// callers in a batch about something else; the widening is the load-bearing part
// and the doc says what it does.
// ── WHY IT IS EVERY SYNTHETIC NODE, NOT JUST _TRANSIT ─────────────────────
// It filtered on the name `_TRANSIT` alone, which made a whole shape of stray
// invisible: a bin recorded on a DIFFERENT synthetic node — a node group or a
// lane root — unclaimed, with no anomaly stamp. Nothing lists it, no floor
// covers it, and no selector will hand it out, because a bin belongs in a
// concrete slot and a group is not somewhere a bin can physically be. Observed
// on the rig as bin 37 at SYN_COMP, sitting unowned and unseen for a whole run
// while the page beside it showed one row.
//
// The widening is small by measurement, not by hope: on a healthy lane-stress
// run the non-_TRANSIT synthetic population was ONE bin, so this surfaces a real
// stray rather than flooding the operator with legitimate rows.
//
// anomaly_at is NOT required. Requiring it would re-hide exactly this shape —
// the stamp is written by the paths that KNOW they stranded something, and a bin
// nobody stamped is the one nobody noticed. Ordering still puts stamped rows
// first (NULLS LAST) so the diagnosed ones read at the top.
//
// ── EXCEPT THE CARRIER NODES ──────────────────────────────────────────────
// `_ROBOT:<vehicle>` is synthetic and its bins are unclaimed, so they matched
// both predicates and this listed them — which put "a bin riding a robot" on the
// operator's needs-physical-recovery list. That is the precise error the carrier
// node exists to avoid: a bin whose location is known exactly is not lost. Worse
// than the noise, the recovery button was then live on it, and "I found it, it's
// at X" would have moved a bin off a robot still carrying it (RecoverTransitAnomaly
// now refuses that too).
//
// Excluded by prefix rather than by narrowing back to `_TRANSIT`, because the
// widening above is load-bearing: a bin stray at a node group or a lane root is
// still an anomaly nobody else lists.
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
// is still on that robot's deck: `_ROBOT:<vehicle>`. One spelling, here, because
// three layers match on it (this package's queries, the engine's sweep, the www
// bins page) and a second literal is how they drift apart.
const CarrierNodePrefix = "_ROBOT:"

// CarrierNodeSQL / NotCarrierNodeSQL match (or exclude) the carrier nodes by
// name.
//
// THE UNDERSCORE IS ESCAPED, and it has to be: `_` is LIKE's single-character
// wildcard, so the obvious `LIKE '_ROBOT:%'` means "any character, then ROBOT:".
// Nothing in the live node set collides today — `_TRANSIT` does not match — so
// this was latent rather than broken, which is exactly the kind of thing that
// stops being latent when someone adds a node type.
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

// NodeTileState holds summary flags for rendering a node tile. The
// struct lives in shingocore/domain (Stage 2A.2); this alias keeps
// the bins.NodeTileState name that the NodeTileStates aggregator
// below and downstream callers (page-data builder, www handlers)
// reference.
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
// stale staged status — both in one transaction. The staging clear composes
// the same guard as arrival (helpers.StagingOwnsStatusSQL), so it never flips
// a status the staging machine does not own.
//
// A manual Move bypasses the arrival paths (ApplyArrival / recovery) that
// re-derive staging, so a bin staged at a lineside node would otherwise stay
// staged after relocating to a storage slot. Callers pass clearStaging=true
// only when the bin was staged and the destination is a storage slot.
func MoveAndClearStaging(db *sql.DB, binID, toNodeID int64, clearStaging bool) error {
	return move(db, binID, toNodeID, clearStaging, false, nil)
}

// MoveByHandAnnounced is the hand move (MoveAndClearStaging's statement) with
// the landing verb run in the move's own transaction (Lane H, H.2): the admin
// move announces its drop as an outbox row that commits with it, where it used
// to broadcast a Bound after the commit.
//
// offTransit is a bin coming off `_TRANSIT` or a robot's carrier node, and the
// move clears the transit anomaly with it: `anomaly_at` and `anomaly_note`
// describe a bin nobody could locate, and the moment somebody puts it at a real
// node both are false. The operator's manual move used not to clear them (bin 5
// sat at its correct home on 2026-08-24 still carrying a 2026-05-12 stamp and a
// note naming a park point).
func MoveByHandAnnounced(db *sql.DB, binID, toNodeID int64, clearStaging, offTransit bool, onPlaced helpers.OnPlaced) error {
	return move(db, binID, toNodeID, clearStaging, offTransit, onPlaced)
}

func move(db *sql.DB, binID, toNodeID int64, clearStaging, clearAnomaly bool, onPlaced helpers.OnPlaced) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// The landing's fields come back from the move's own statement
	// (helpers.ArrivalReturningSQL), so announcing it costs no read.
	placed := helpers.Placed{BinID: binID}
	err = helpers.ScanPlaced(tx.QueryRow(`UPDATE bins SET node_id=$1, updated_at=$3 WHERE id=$2 AND (node_id IS NULL OR node_id != $1) `+
		helpers.ArrivalReturningSQL, toNodeID, binID, clock.Now().UTC()), &placed)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("bin %d is already at node %d", binID, toNodeID)
	}
	if err != nil {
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

// binExecer is satisfied by both *sql.DB and *sql.Tx, so the claim primitive can
// run standalone (Claim) or inside a caller's transaction (ClaimTx) — the latter
// lets the hard claim commit atomically with the reservation confirm.
type binExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

// Claim marks a bin as claimed by an order to prevent double-dispatch.
// Fails if the bin is locked or already claimed by another order.
//
// Demoted-CAS guard: additionally requires this order's pending
// reservation to exist (placed by ClaimForDispatch's Acquire step) so
// a concurrent claimer without a reservation cannot steal the bin even
// if it passes the claimed_by check. claimed_by IS NULL stays as
// defense-in-depth for the mixed-binary rollback window.
//
// Owner-idempotent: the CAS is (claimed_by IS NULL OR claimed_by=$1),
// mirroring nodes.ClaimSlotTx. A re-claim by the SAME order succeeds instead of
// hitting 0 rows — so a claim that committed but whose reservation confirm did
// NOT (a transient DB error / core restart between the two writes) heals on the
// next retry rather than wedging codeClaimFailed forever. The EXISTS(pending)
// seatbelt is untouched: a claim without a live reservation still affects 0 rows.
func Claim(db *sql.DB, binID, orderID int64) error {
	return claimBin(db, binID, orderID)
}

// ClaimTx is Claim inside a caller-provided transaction, so the hard claim can
// commit atomically with the reservation pending→confirmed flip — closing the
// claim/confirm non-atomicity wedge. Identical demoted-CAS + owner-idempotent
// seatbelt as Claim.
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

// FindEmptyCompatible finds an unclaimed, available bin with no manifest that is
// compatible with the given payload code (via payload_bin_types) at an enabled
// physical node. Prefers bins in the given zone, then falls back to any zone.
// FindEmptyCompatible looks for an unclaimed empty bin matching payloadCode,
// preferring preferZone. excludeNodeID > 0 omits bins parked at that node —
// pass the order's destination node so the caller never receives a same-node
// bin (would produce a fleet order with src == dst, which the fleet cancels
// and the threshold demand re-fires, producing an order spam loop). Pass 0 to
// disable exclusion. See SHINGO_TODO.md "Same-node retrieve" entry.
//
// Empty-bin definition (post-2026-04-27 fix): COALESCE(payload_code, ”) = ”.
// A bin with no payload_code is empty by definition — manifest is a
// derived/stale field that's unreliable when bins go through arrival
// transitions. The previous filter `(manifest IS NULL OR payload_code = ”)`
// was brittle around NULL-vs-empty-string (a bin with manifest=” and
// payload_code=NULL evaluated to `false OR NULL`, treated as falsy in
// WHERE, silently rejecting genuinely-empty bins). An earlier attempt
// added `manifest_confirmed = false` but that's too strict — it requires
// the operator to have explicitly cleared the confirmation, which doesn't
// happen on every arrival path. Plant test 2026-04-27 (order #462 stuck
// on 'awaiting inventory' with empties at SMN_002 / SMN_003 visible).
//
// Compatibility enforcement: the payload_bin_types rule, via
// PayloadBinTypeRuleArm. Rows say "this payload IS allowed in this bin type",
// and where a payload has rows the rule is HARD — carriers are not flexed
// (2026-09-14 ruling). Absence of rows means the payload has not been described
// yet, not that anything goes: the fallback exists because the previous form
// used hard INNER JOINs that eliminated every candidate when no rules existed,
// which caused the 2026-04-27 starvation. Since 2026-09-14 every sourcing
// reader composes this rule; it is no longer one reader's private check.
// FindEmptyCompatibleInGroup is FindEmptyCompatible scoped to descendants of
// a synthetic group node (NGRP / LANE). Used by planTransport when the
// edge sends a source-group constraint, so an empty-bin retrieve picks from
// the configured supermarket instead of any compatible empty in the system.
//
// Mirrors FindEmptyCompatible's availability gates (EmptyCarrierWhere plus the
// payload_bin_types rule) but adds a recursive descendant
// filter rooted at groupNodeID. excludeNodeID > 0 skips bins at that node
// (typically the destination — same-node retrieve guard).
//
// Bug origin: pre-fix planRetrieveEmpty called the unscoped FindEmptyCompatible
// regardless of order.SourceNode, so a multi-supermarket plant (Hopkinsville,
// 2026-05-14) saw retrieve_empty pull empties from whichever supermarket had
// the lowest bins.id — typically the empty-tote return area, not the
// configured Inbound supermarket.
// FindEmptyOfTypeInGroup returns an empty carrier of ONE bin type from within a
// node group. The typed twin of FindEmptyCompatibleInGroup, for a loader that
// has declared a carrier mix.
//
// THE TYPE IS IN THE QUERY, not applied to the result, and that is the whole
// point. Asking the group for any empty and then rejecting the wrong type would
// let one carrier of the wrong type mask every right-typed one behind it — the
// group returns its best candidate, not a list.
//
// No payload-compatibility clause: this is an empty carrier and the type IS the
// requirement. The payload rules exist to stop a part going into a carrier that
// cannot hold it; here a person has said which carrier they want.
//
// ── RECURSES THE SUBTREE, AND THE PLANT HAS A SECOND ANSWER ──────────────────
//
// DescendantsOf walks the whole subtree, so a NESTED GROUP's slots are in scope
// here: an empty parked inside a group inside this group is a candidate.
//
// The retrieve resolver answers the same question differently.
// binresolver.GroupResolver.scanForBestBin iterates DIRECT CHILDREN only and
// silently skips a synthetic child that is not a LANE — so for a LOADED carrier,
// a nested group is invisible.
//
// Same question, two live answers, split by what is being sourced. Predates the
// kanbans program and is not caused by it. NESTING SEMANTICS FOR
// SOURCING IS AN OPEN OWNER RULING: kanbans sidestep it (refused at
// save time unless flat), every other group still lives with it, and whoever
// needs it decided should get the ruling rather than quietly change one side.
//
// FindEmptyCompatibleInGroup below carries the same property for the same reason.
//
// want is the height wanted (preferredEmptyOrder); the zero Height wants none. Every
// empty finder below takes it the same way.
func FindEmptyOfTypeInGroup(db *sql.DB, binTypeCode string, groupNodeID, excludeNodeID int64,
	asker reservations.DigAsker, want domain.Height) (*Bin, error) {

	if binTypeCode == "" {
		return nil, sql.ErrNoRows
	}
	// NO FENCE HERE. A group-scoped need names its group explicitly, so the
	// question "may this asker source from that group" is a disposition the
	// finder answers with a cause (MG3-2), not something the query hides. The
	// dig exclusion is different — it is about which LANE inside the group is
	// contended, which only the query can see.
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

// CountEmptyOfTypeInGroup counts what FindEmptyOfTypeInGroup can see.
//
// THE SAME WHERE, LITERALLY — EmptyOfTypeInGroupWhere, interpolated by both. The
// level keeper subtracts this count from the group's declared level, and if the
// count could see a carrier the finder cannot, the keeper would decide the group
// was stocked while every press pull queued for want of one. "The keeper counts
// six, the press finds none" is the failure this construction makes unspellable,
// and TestEmptyOfTypeInGroup_CountAndFindAgree asserts the equivalence directly
// (find != nil ⟺ count > 0) rather than trusting the shared text.
//
// No exclude-node argument: the finder takes one so a caller can avoid sourcing
// from the node it is delivering to, which is a question about one ASK. A level
// is a property of the whole group, so the count passes 0 — exclude nothing.
//
// THE HEIGHT IS THE CALLER'S, and appended as the finder appends it (HeightArm):
// the keeper's resident, the stack cap and the capacity gate pass none (tops &
// bottoms is no stock of a level), the tops & bottoms row's cap passes
// TopsAndBottomsOnly.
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
// binresolver.ResolveStoreVacated). EmptyOfTypeInGroupWhere itself (its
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

// FindEmptyOfType returns an empty carrier of ONE bin type from anywhere,
// preferring the destination's zone. The typed twin of FindEmptyCompatible.
//
// ── THE ZONE PREFERENCE IS DELIBERATE, AND IT IS DEREK'S ────────────────────
//
// Round 1's census found this arm carrying no written justification anywhere
// and flagged it "ask, do not remove". Asked and answered (owner, 2026-08-17):
// Derek added plant-wide empty sharing on purpose — prefer the destination's
// zone, then take from ANYWHERE — to keep lines running and share empties
// rather than run pure-strict. A line that has run out of carriers is a line
// that has stopped, and a nearby empty in the wrong zone is worth more than a
// correctly-zoned one nobody can reach.
//
// So: PREFERENCE, never restriction. The zone query is tried first and the
// any-zone query answers when it finds nothing, which is what makes this
// sharing rather than fencing. That ordering is the whole semantic.
//
// AND IT IS WHY THE FENCE HAD TO BE ADDITIVE. Phase 3 does not narrow this arm;
// it adds one exception to it — kanbans with strict on —
// and everything else keeps sharing exactly as before. A read with no order
// in hand (the zero EmptyFence) renders neither the CTE nor the arm, and runs
// Derek's query unchanged, byte for byte; an ask renders them, and in a plant
// with no strict kanban they hide nothing.
//
// The level keeper is this preference's first deliberate user: its top-off asks
// pass the destination group's zone, so a carrier near the group it is filling
// is preferred over one across the plant. That is also what made the
// self-sourcing defect easy to hit — the group's own positions share its zone,
// so preferZone ranked its own carriers FIRST — which is now rule (ii)'s job to
// prevent rather than a reason to distrust the preference.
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

	// TWO PARAMETERS, NOT ONE STRUCT. The fence is POLICY — config-born, changes
	// at save time, keyed on supports and origin. The dig exclusion is PHYSICAL
	// CONTENTION — reservation-born, changes per dig, keyed on order identity. A
	// DigAsker field on EmptyFence would teach every later reader that fences are
	// dig-aware policy, which is the two-questions-one-spelling drift this whole
	// family exists to prevent. One extra parameter is cheaper than one lie in a
	// type name.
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
		// A REAL ERROR PROPAGATES; only none-found falls through to any-zone.
		//
		// This arm read `if err == nil && b != nil` until MG3-1 — it swallowed
		// EVERY error, so a zone query that could not run was indistinguishable
		// from a zone with no carriers, and the fallback quietly answered for it.
		// Its untyped twin has always propagated; two copies of one query with
		// different error handling is exactly the drift the family ends.
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	q, args := build(false)
	return ScanBin(db.QueryRow(q, args...))
}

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

// ReleaseStaged turns a STAGED bin back to available, and reports whether it
// did. A bin in any other status is left exactly as it is and released=false.
//
// The guard is in the statement, not in a caller's earlier read. This was
// `WHERE id=$1` and nothing else, so a release aimed at a flagged or
// maintenance bin wrote available over it and reported success; the recovery
// door guarded in Go with a read first, which a concurrent write could still
// slip between. The returned bool is the one answer to "was it staged".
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
// transitNodeID. Idempotent: if the bin is already at transitNodeID, the
// row is left unchanged and nil is returned. Distinct from Move (which
// errors on a no-op same-node move) because vendor pickup events legitimately
// retry. Does not touch claimed_by or status — see BinService.MoveToTransit
// for the design rationale.
//
// A PICKUP STARTS A NEW EPISODE, so the anomaly note goes. Arrival does not
// clear it, and the stranded inference keeps the first note of an episode
// rather than overwriting it — a note left over from a bin's last loss would
// otherwise be kept as this one's. anomaly_at is left alone: that stamp has
// its own writers and readers, and nothing here needs it changed.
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
	// Bumped: the lift ended the carrier's generation (a streamed bin).
	Bumped bool
	// Epoch is delta_epoch as the statement left it; LiftedAt is the lifted_at
	// this lift wrote (set only when Bumped), at the database's microsecond.
	Epoch       int64
	LiftedAt    time.Time
	Count       int
	PayloadCode string
}

// LiftToTransitTx is the lift (Lane H, DECISIONS D11 (i)), on the caller's
// transaction: the bin moves to the transit node and, for a STREAMED bin, its
// generation ends here — delta_epoch+1 and lifted_at=now in the same
// statement, returned by it (+0 statements for the bump).
//
// Streamed means a count stream ran on the bin's current generation: it is
// lifted from a node a station binds at (helpers.NodeNotASeatSQL is false for
// the node it is leaving — the landing's own judgement, so the two cannot
// disagree; a group's child is such a node when a station claims or publishes
// it), or the lifting order's station holds a delta scope for the bin at this
// generation (a release's fence writes one; the PK lookup makes it an index
// probe). The judgement is spelled once per CASE arm, three times in the SET,
// +0 statements; for a group's child each reads the claims mirror, a scan of
// style_claims. A storage lift bumps nothing: no reader of a generation is
// there, and a bump would be three statements for nobody (DESIGN-H §11(c):
// the lifted ledger row and the boundary's exception read and write,
// BinService.Lift).
//
// THE BUMP IS NOT ANNOUNCED HERE, the named exception to "bump and announce
// are inseparable" (TestTheLiftIsTheOneUnannouncedBump): the bin is at
// _TRANSIT, which no station models, and the pickup message the caller writes
// in this transaction, carrying the new epoch, is the announcement.
//
// A STORAGE LIFT KEEPS THE STAMP (decision 44b): lifted_at is the close of the
// generation the last seat lift ended, and a lift that ends none does not move
// it, so a late window of that generation still applies after the cart has
// been set down in storage and lifted again. Bumped is whether THIS statement
// wrote the stamp (lifted_at equal to its own now), not whether one is set.
//
// THE STAMP NAMES WHERE (v175): lifted_from_node_id is the node the bin stood
// at as the streamed generation ended (the old node_id, read in the same SET),
// written and kept exactly as lifted_at is, so the applier books a late draw
// of that generation at the position it was counted at (+0 statements).
//
// Idempotent like MoveToTransit: a bin already at the transit node is left
// alone (Moved false). The anomaly note goes, as MoveToTransit's comment says.
//
// EVERY lift, streamed or not, stamps last_lift_at=now in the same statement
// (+0): the one writer of the vacate fact's floor (LeftSince). A retry that
// moves nothing writes nothing, so a replayed pickup of a bin already at
// _TRANSIT never re-stamps it.
func LiftToTransitTx(tx *sql.Tx, binID, transitNodeID int64, station string, now time.Time) (Lift, error) {
	streamed := `(NOT ` + helpers.NodeNotASeatSQL + `
		OR EXISTS (SELECT 1 FROM inventory_delta_dedup dd
		            WHERE dd.station_uid = $4 AND dd.scope_kind = 'bin'
		              AND dd.scope_key = bins.id::text AND dd.epoch = bins.delta_epoch))`
	var (
		l        Lift
		liftedAt sql.NullTime
		bumped   bool
	)
	err := tx.QueryRow(`UPDATE bins SET node_id=$1, anomaly_note='', updated_at=$3::timestamptz,
			delta_epoch = delta_epoch + CASE WHEN `+streamed+` THEN 1 ELSE 0 END,
			lifted_at = CASE WHEN `+streamed+` THEN $3::timestamptz ELSE lifted_at END,
			lifted_from_node_id = CASE WHEN `+streamed+` THEN node_id ELSE lifted_from_node_id END,
			last_lift_at = $3::timestamptz
		WHERE id=$2 AND (node_id IS NULL OR node_id != $1)
		RETURNING delta_epoch, lifted_at, lifted_at IS NOT DISTINCT FROM $3::timestamptz, uop_remaining, payload_code`,
		transitNodeID, binID, now, station).Scan(&l.Epoch, &liftedAt, &bumped, &l.Count, &l.PayloadCode)
	if errors.Is(err, sql.ErrNoRows) {
		return Lift{}, nil
	}
	if err != nil {
		return Lift{}, fmt.Errorf("lift bin %d: %w", binID, err)
	}
	l.Moved = true
	if bumped && liftedAt.Valid {
		l.Bumped, l.LiftedAt = true, liftedAt.Time.UTC()
	}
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

// LiftedAt reads bins.lifted_at: when the bin's latest generation change was
// a lift, or nil when it was not (a reset since clears it; a landing does
// not). One read; the produce ingest's fence takes it only on an epoch
// mismatch.
func LiftedAt(db *sql.DB, binID int64) (*time.Time, error) {
	var t sql.NullTime
	if err := db.QueryRow(`SELECT lifted_at FROM bins WHERE id=$1`, binID).Scan(&t); err != nil {
		return nil, err
	}
	if !t.Valid {
		return nil, nil
	}
	v := t.Time.UTC()
	return &v, nil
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
// the bin last was, so the operator gets a map pin instead of a search.
//
// COALESCE on anomaly_at preserves an earlier stamp — the anomaly state is
// "still unresolved", not "happened at exactly this moment" — but the NOTE is
// overwritten, because a later sweep may have a better answer than the first
// one did and stale coordinates are worse than none.
//
// AN UNCHANGED NOTE WRITES NOTHING. The stranded sweep calls this every two
// seconds for every stranded bin, and it used to rewrite identical bytes each
// time and bump `updated_at` with them — 43,200 no-op writes a day per bin, on
// the column that is otherwise the obvious "when did this bin last do
// something" proxy.
//
// The `anomaly_at IS NULL` half of the guard is not decoration: a bin recovered
// by RecoverToNode keeps its note (only the stamp is cleared), so a bin
// stranded again in exactly the same way would match its own leftover text and
// the guard alone would skip the re-stamp. The bin would then be lost and not
// flagged.
func MarkAnomalyWithNote(db *sql.DB, binID int64, note string) error {
	now := clock.Now().UTC()
	_, err := db.Exec(`UPDATE bins SET anomaly_at=COALESCE(anomaly_at, $2), anomaly_note=$3, updated_at=$2
		WHERE id=$1 AND (anomaly_note IS DISTINCT FROM $3 OR anomaly_at IS NULL)`, binID, now, note)
	return err
}

// MarkAnomaly stamps bins.anomaly_at = NOW(). Idempotent — repeated calls
// just bump the timestamp, since the anomaly state is "still unresolved"
// rather than "happened at exactly this moment."
func MarkAnomaly(db *sql.DB, binID int64) error {
	_, err := db.Exec(`UPDATE bins SET anomaly_at=$2, updated_at=$2 WHERE id=$1`, binID, clock.Now().UTC())
	return err
}

// ClearAnomaly clears bins.anomaly_at.
func ClearAnomaly(db *sql.DB, binID int64) error {
	_, err := db.Exec(`UPDATE bins SET anomaly_at=NULL, updated_at=$2 WHERE id=$1`, binID, clock.Now().UTC())
	return err
}

// RecoverToNode moves a bin to toNodeID and clears its anomaly flag in a
// single UPDATE — the persistence side of the operator's transit-anomaly
// recovery action. Caller validates that the destination is physical and
// empty.
//
// THE NOTE GOES WITH THE STAMP. It used to clear only anomaly_at, so a bin an
// operator had just walked out and found kept a sentence saying nobody knew
// where it was, naming a robot's coordinates from the episode that had just
// ended. Invisible while the page rendered the note only for `_TRANSIT` rows —
// and this change makes it visible on a carried row, which is what turns a
// stale note from unnoticed into wrong on screen.
//
// This does NOT retire MarkAnomalyWithNote's `OR anomaly_at IS NULL` guard.
// ClearAnomaly and RecordCount both clear the stamp and keep the note — a
// cycle count is the live path — so a bin stranded again in exactly the same
// way can still match its own leftover text, and without that half of the
// guard the re-stamp would be skipped and the bin would be lost and unflagged.
//
// onPlaced is the landing verb (Lane H, H.2): an operator who found a lost
// carrier at a seat has placed it there as surely as a robot, so the seat
// hears of it, in this statement's transaction. Nil announces nothing and
// runs the one statement alone, as it always did.
func RecoverToNode(db *sql.DB, binID, toNodeID int64, onPlaced helpers.OnPlaced) error {
	q := `UPDATE bins SET node_id=$1, anomaly_at=NULL, anomaly_note='', updated_at=$3 WHERE id=$2 ` + helpers.ArrivalReturningSQL
	placed := helpers.Placed{BinID: binID}
	if onPlaced == nil {
		return helpers.ScanPlaced(db.QueryRow(q, toNodeID, binID, clock.Now().UTC()), &placed)
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := helpers.ScanPlaced(tx.QueryRow(q, toNodeID, binID, clock.Now().UTC()), &placed); err != nil {
		return err
	}
	if err := onPlaced(tx, placed); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordCount updates UOP and records the count timestamp. Accepts
// *sql.DB or *sql.Tx so the service layer can wrap the count, its
// bin_uop_ledger insert and its announcement in one transaction. Item 19: cycle
// counts now write a bin_uop_ledger row (OpCycleCount) — see
// BinService.RecordCount.
// A SUCCESSFUL COUNT CLEARS anomaly_at, and that is the point of the flag.
//
// anomaly_at means "this carrier has had counts refused — cycle count it". It
// used to survive the count. So doing exactly what the flag asked for did not
// clear it, the mark accumulated permanently, and every carrier ended up
// flagged forever: at Hopkinsville on 2026-08-02, all ten bins carried it, seven
// of them counted AFTER being flagged and still flagged, the oldest since May.
// A signal that is set on everything and never cleared says nothing, so the
// "which carrier do I go count" answer the count history page exists to give had
// quietly become "all of them".
//
// Cleared HERE, in the same statement as the count, rather than in the service
// layer: the two cannot then disagree, and every caller of RecordCount gets it
// without having to remember.
//
// NOT a delta_epoch bump, and the reason is the in-flight window. A count
// corrects the number inside the carrier's current life; the station holding
// it keeps counting while the count is taken, and some of its count messages
// are still on the wire when Core writes the number. Bumping would stale-drop
// every one of them: Core would discard windows the station had already taken
// off its own count, and both sides would stay high by them for the rest of
// the carrier's life. Keeping the epoch lets those windows apply on top of the
// counted number at Core, and the fence (BinService.RecordCount reads the
// counting station's applied_net and last_seq in this transaction and sends
// them on the UOPAdjustment) lets the station subtract the same windows from
// its own copy, so both sides agree.
//
// (This used to say a bump would strand "an Edge that has no way to learn the
// new value". That stopped being true when bumpEpoch began announcing every
// bump; it was never the reason that holds.)
//
// Returns the bin's delta_epoch, the name of the node it is at ("" when at
// none) and where the count's announcement may go (LifecycleAddressSQL), read
// in the same statement, so the caller's announcement and cursor read name the
// generation this count was written into and the address costs no statement.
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

// HasNotes returns a map indicating which bins carry a note a person wrote.
//
// A NOTE IS AN AUDIT ROW WHOSE ACTION IS "note:<type>" — the add_note door
// (store.AddBinNote) is its only writer. Every other bin audit row is the
// system's own record of a move, a count or a status change; counting those
// lit the bins page's notes flag on every bin that had ever moved (pinned by
// www TestBinsPage_NotesFlagIsAPersonsNote).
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

// FindPartialToFinish is the oldest-held UNFINISHED carrier of payloadCode —
// its part set, its count above 0 and below the part's capacity — standing in
// any of the named places or under them: a refill that would fill a carrier of
// the part takes one of these to finish before a fresh empty. Oldest by when it
// entered its home (held_since), its original load and creation after; never a
// carrier buried in a lane, held by an order, on hold, or in another order's
// dig. sql.ErrNoRows when there is none.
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
	  AND (n.parent_id IS NULL OR n.depth IS NULL OR `+helpers.ReachableSQL("n")+`)`, payloadP) +
		ExcludeNodeArm(excludeP) +
		NotForeignDugArm(a.add(string(reservations.ModeDig)), a.add(asker.OrderID), a.add(asker.LaneOwner)) + `
	ORDER BY COALESCE(b.held_since, b.loaded_at, b.created_at) ASC, b.id ASC
	LIMIT 1`
	return ScanBin(db.QueryRow(q, a.vals...))
}
