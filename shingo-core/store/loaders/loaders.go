// Package loaders holds the Core-owned bin-loader aggregate (loader refactor
// cutover): bin_loaders + bin_loader_homes + bin_loader_payloads. The loader's
// identity and per-position/per-payload replenishment config live here, on
// Core, replacing the Edge style_node_claims encoding.
//
// Free functions over *sql.DB mirror the store/demands sub-package; the outer
// store/ keeps one-line delegate methods on *store.DB (store/loaders.go).
//
// These reads/writes back the Core-owned loader read path: the aggregate the
// Edge syncs into its core_loaders cache and resolves loaders from.
package loaders

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"shingo/protocol"
	"shingocore/store/internal/helpers"
)

// Key mints the opaque wire/identity token for a loader from its surrogate id:
// "loader:<id>". The constant prefix keeps it obviously-a-loader and greppable and
// guarantees it never collides with a node name (the identity-as-node trap). There is
// NO plant/factory prefix — cross-plant federation is not a goal, so no per-plant
// config value is needed (decision §0-10). Core is the sole minter; Edge propagates
// the token off the wire (LoaderInfo.LoaderKey) and never re-derives it.
func Key(id int64) string { return "loader:" + strconv.FormatInt(id, 10) }

// Enum values: layout = shared_window | dedicated_positions; role = produce |
// consume; replenishment = operator | threshold. A produce loader is operator
// (operator stages/clears at the board) or threshold (UOP threshold replenishment).
// A consume loader (unloader) is always operator — the window-queue drain.
// "auto" was renamed to "threshold" (v40 migration) once the legacy bin-count
// floor was retired, so "auto" no longer conflates threshold with bin-count.
//
// The strings themselves are single-sourced in protocol/: these values cross
// the wire, and Edge spells the same vocabulary in shingo-edge/domain, so a
// disagreement is a defect that reaches the floor rather than a style
// difference. The names and the local surface are unchanged.
const (
	RoleProduce = string(protocol.ClaimRoleProduce)
	RoleConsume = string(protocol.ClaimRoleConsume)

	LayoutSharedWindow       = protocol.LoaderLayoutSharedWindow
	LayoutDedicatedPositions = protocol.LoaderLayoutDedicatedPositions

	ReplenishmentOperator  = protocol.LoaderReplenishmentOperator
	ReplenishmentThreshold = protocol.LoaderReplenishmentThreshold

	// home_kind discriminates a dedicated loader's members: a HOME is a position
	// the cell binds to (payload pinned, or blank when not yet assigned); a BUFFER
	// is a kept-partial slot with no pinned payload. Source ranks homes ∪ buffers;
	// an unpinned home (kind=home, blank payload) is inert. Replaces the
	// blank-payload overload (D4 / round-3 Call 2).
	HomeKindHome   = protocol.LoaderHomeKindHome
	HomeKindBuffer = protocol.LoaderHomeKindBuffer
)

// Loader is the aggregate root: a bin loader (produce) or unloader (consume)
// anchored at a core node. bin_loaders.config_gen is still bumped on every
// config-affecting write and no longer read: the downward sync stopped carrying
// it, and the column stays because a previous build's loaderCols names it.
type Loader struct {
	ID            int64      `json:"id"`
	Name          string     `json:"name"`
	Role          string     `json:"role"`
	Layout        string     `json:"layout"`
	Replenishment string     `json:"replenishment"`
	OutboundDest  string     `json:"outbound_dest"`
	InboundSource string     `json:"inbound_source"`
	ArchivedAt    *time.Time `json:"archived_at,omitempty"` // soft-delete marker; nil = active (step 7)
	// FunnelWindows restricts a shared-window loader to ONE window at a time:
	// inbound empties all go to its first window on a budget of 1, instead of
	// spreading one bin per window across a budget of the window count.
	//
	// This replaces the plant-wide Edge config key `loaders_multi_window`, which
	// could only answer for every loader at once, so a plant needing the funnel
	// for one loader imposed it on all of them. How a loader is fed is a fact
	// about that loader, not about the site.
	//
	// STATED AS THE RESTRICTION rather than as "multi_window", so that FALSE --
	// the Go zero value, the column default, the value an older Core omits from
	// the wire, and the value a bare struct literal carries -- all mean "spread",
	// which is what every loader does today. The inverted name costs one negation
	// at the read site and saves a special case at each of the five places a
	// default could otherwise be silently wrong.
	//
	// IGNORED by dedicated_positions loaders: their positions are independent
	// one-bin slots that never shared a budget, so there is nothing to funnel.
	FunnelWindows bool `json:"funnel_windows"`

	// AcceptPartials lets an UNLOADER be fed a partly drained carrier. By
	// default a consume loader's windows are drain windows and the source finder
	// hands them full carriers only (dispatch.requiresFullCarrier); this is the
	// loader saying a partial is worth the trip.
	//
	// Consume only: the service refuses it on a produce loader. FALSE is the
	// column default, the Go zero value and what a client omitting the field
	// sends, so every path that does not say otherwise keeps the full-carrier
	// rule.
	AcceptPartials bool `json:"accept_partials"`

	// AutoPush lets an UNLOADER re-pull its next full when a CLEAR, a PUSH
	// EMPTY or its own empty-out landing frees a window. It is carried to the
	// Edge on LoaderInfo, because the stored claim that used to hold it is
	// retired for Core-owned loaders. Consume only; the service refuses it on a
	// produce loader. FALSE — the default and what a client omitting it sends —
	// is every Core-owned unloader's behaviour until a plant turns it on.
	AutoPush bool `json:"auto_push"`

	// FedDirectly says the process works this station directly: it is fed
	// straight by the process rather than pulling from an inbound source. When it is set
	// InboundSource is stored blank, which is what every reader (the Edge
	// included, on LoaderInfo) already keys on; the column is the loader
	// saying so on purpose, so a blank source is a choice and not a slot
	// nobody filled. FALSE for a new loader; v136 backfilled every existing row
	// as inbound_source = '', so no loader's pulling changed.
	FedDirectly bool `json:"fed_directly"`

	// PulledDirectly is FedDirectly's outbound mirror, on any loader but a
	// two-stage unloader's stage 1: the process pulls the carriers it finishes
	// straight off its windows, so they are not sent anywhere, and OutboundDest
	// is stored blank. On a pair's stage 2 Core also makes the windows a group
	// a line can name as its source, and the empty finders hand that group's
	// finished carts to a request naming it; any other loader's windows are
	// named as they stand. FALSE for every loader until a plant turns it on.
	PulledDirectly bool `json:"pulled_directly"`

	// HoldLoaded: a stage-2 loader's toggle - a bin loaded onto a carrier at
	// one of its windows holds until the operator pushes it (or the dwell
	// expires), so the load can finish before an order takes the cart away.
	// FALSE is today's behavior: the load registers and the cart is
	// sourceable at once.
	HoldLoaded bool `json:"hold_loaded"`

	// DwellMinutes is HoldLoaded's safety net: the minutes a loaded cart
	// stays held when nobody pushes. The default is 5; the dwell is the
	// loader's, because the hold is the loader's way of working.
	DwellMinutes int `json:"dwell_minutes"`

	// BoardHidesIdle: the station's Edge board leaves off a card or home
	// with nothing to do, and says how many it left off. An operator-ordered
	// station still shows an empty spot, since that is where the operator orders
	// the next empty. v157 backfilled replenishment = threshold, which is what
	// the board did before this was a setting.
	BoardHidesIdle bool `json:"board_hides_idle"`

	// BoardShowsAllParts: the board lists every part the station takes, with
	// the ones a running style needs marked ACTIVE and sorted first, rather
	// than only the running style's parts. v157 backfilled replenishment =
	// operator, which is what the board did before this was a setting.
	BoardShowsAllParts bool `json:"board_shows_all_parts"`

	// NoClearPartials turns off a dedicated loader's "Clear partials": the
	// station's board never asks a driver to pull a home's full so that a
	// buffer partial of its part can go home (the section and its cards are
	// not drawn), and the home clear's door refuses (engine.ClearLoaderHome).
	// The buffer's partials stay in the loader's source pool (Home.InSourcePool).
	// Stated as the restriction, as FunnelWindows is, so FALSE -- the column
	// default (v176), the Go zero value, what a client omitting it sends and
	// what an older Core leaves off the wire -- is the clear every loader has.
	NoClearPartials bool `json:"no_clear_partials"`

	// StationUID names the Edge that works this loader, by its
	// edge_registry.station_uid (bin_loaders.station_uid; v178): that Edge makes
	// the station's operator screen and keeps its windows on it, and every other
	// Edge takes nothing of it. Carried on the wire as LoaderInfo.EdgeStationUID,
	// with the Edge's display name beside it. Blank -- the column default, the Go
	// zero value, what every loader read before v178 and what a client omitting
	// it sends -- picks no Edge. The service checks a newly picked uid against
	// the registry (LoaderService.checkEdge); nothing here does.
	StationUID string `json:"station_uid"`

	// Drains is what an UNLOADER pulls from its inbound source beside its
	// fulls: the part-less carrier states a plant ticked (v165, DrainStates).
	// Empty — the default, and what every row read before a box was ticked —
	// drains nothing. Where a box may be on is the service's
	// (LoaderService.checkDrains); the pull is dispatch.DrainLoader. Not on
	// LoaderInfo: the Edge is never told.
	Drains DrainStates `json:"drain_states"`

	// SecondStageLoaderID links the stage-1 half of a two-stage unloader to its
	// stage 2, so the two are set up, shown and edited as one unloader. Set on the
	// stage-1 row only; NULL on every other loader. Each stage still runs as its
	// own loader; the Edge learns only that a stage 1 leaves its carts bare
	// (LoaderInfo.LeavesBare), and Core's CLEAR stamps each cart's own marker.
	SecondStageLoaderID *int64 `json:"second_stage_loader_id"`
}

// TakesBareSQL is "some live stage 1 names this loader as its second stage"
// over the bin_loaders row aliased alias: LoaderInfo.TakesBare's fact, in SQL.
func TakesBareSQL(alias string) string {
	return `EXISTS (SELECT 1 FROM bin_loaders s1 WHERE s1.second_stage_loader_id = ` + alias +
		`.id AND s1.archived_at IS NULL)`
}

// ActsAsUnloaderSQL is "this loader's windows act as an unloader's" over the
// bin_loaders row aliased alias: a consume loader, or a two-stage unloader's
// stage 2, which is produce (v168) and still sends the carts it finishes to its
// outbound destination as empties. The Edge's twin is Loader.ActsAsUnloader.
func ActsAsUnloaderSQL(alias string) string {
	return `(` + alias + `.role = '` + RoleConsume + `' OR ` + TakesBareSQL(alias) + `)`
}

// Home is one dedicated position: exactly one payload. The global
// UNIQUE(position_node_id) makes "one payload per position, one loader per node"
// unrepresentable-otherwise — the structural fix for the SLN_002 incident.
//
// The legacy bin-count floor (min_stock) is retired: a loader is operator-driven
// or UOP-threshold-driven, never bin-count-driven. v185 dropped its column.
type Home struct {
	LoaderID       int64  `json:"loader_id"`
	PositionNodeID int64  `json:"position_node_id"`
	PayloadCode    string `json:"payload_code"`
	Kind           string `json:"home_kind"` // HomeKindHome | HomeKindBuffer; "" normalises to home
	UOPThreshold   int    `json:"uop_threshold"`
	SortOrder      int    `json:"sort_order"`
}

// InSourcePool reports whether this member's bins belong in the loader's Source
// candidate pool. A BUFFER slot always does (it holds kept partials). A pinned
// HOME does. An UNPINNED home (dragged in, no payload assigned yet) does NOT — it
// is inert, so a stray bin parked on a half-configured position is never sourced.
// This is the D4 disambiguation: buffer vs unassigned-home, keyed on home_kind,
// not on the overloaded blank payload. (A blank kind reads as home — see UpsertHome.)
func (h Home) InSourcePool() bool {
	return h.Kind == HomeKindBuffer || h.PayloadCode != ""
}

// Payload is one entry in a shared_window loader's allowed set.
type Payload struct {
	LoaderID     int64  `json:"loader_id"`
	PayloadCode  string `json:"payload_code"`
	UOPThreshold int    `json:"uop_threshold"`
}

// Config bundles a loader with its positions (dedicated_positions) and/or
// payload set (shared_window) — the assembled read the downward sync and the
// future runtime LoaderStore consume.
type Config struct {
	Loader   Loader    `json:"loader"`
	Homes    []Home    `json:"homes"`
	Payloads []Payload `json:"payloads"`
}

// loaderCols is every loader read's column list.
const loaderCols = `id, name, role, layout, replenishment, outbound_dest, inbound_source, archived_at, funnel_windows, accept_partials, auto_push, second_stage_loader_id, fed_directly, pulled_directly, hold_loaded, dwell_minutes, board_hides_idle, board_shows_all_parts, no_clear_partials, station_uid, ` + drainCols

// drainCols are the four drain boxes (v165), in Drainable's order, for every
// read and both writes.
const drainCols = `drains_empty, drains_tops_bottoms, drains_leftover, drains_unverified`

type scanner interface{ Scan(...any) error }

func scanLoader(s scanner) (Loader, error) {
	var l Loader
	var archivedAt sql.NullTime
	var secondStageID sql.NullInt64
	var drains [len(Drainable)]bool
	err := s.Scan(&l.ID, &l.Name, &l.Role, &l.Layout, &l.Replenishment,
		&l.OutboundDest, &l.InboundSource, &archivedAt, &l.FunnelWindows,
		&l.AcceptPartials, &l.AutoPush, &secondStageID, &l.FedDirectly, &l.PulledDirectly,
		&l.HoldLoaded, &l.DwellMinutes, &l.BoardHidesIdle, &l.BoardShowsAllParts, &l.NoClearPartials, &l.StationUID, &drains[0], &drains[1], &drains[2], &drains[3])
	if archivedAt.Valid {
		l.ArchivedAt = &archivedAt.Time
	}
	if secondStageID.Valid {
		l.SecondStageLoaderID = &secondStageID.Int64
	}
	l.Drains = drainStatesOf(drains)
	return l, err
}

// CreateLoader inserts a loader and returns its id. The surrogate id IS the loader's
// identity (minted onto the wire as the loader_key token); role + layout are fixed
// after creation.
func CreateLoader(db *sql.DB, l Loader) (int64, error) {
	var id int64
	drains := l.Drains.columns()
	err := db.QueryRow(`
		INSERT INTO bin_loaders (name, role, layout, replenishment, outbound_dest, inbound_source,
			funnel_windows, accept_partials, auto_push,
			second_stage_loader_id, fed_directly, pulled_directly, hold_loaded, dwell_minutes,
			board_hides_idle, board_shows_all_parts, no_clear_partials, station_uid, `+drainCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22) RETURNING id`,
		l.Name, l.Role, l.Layout, l.Replenishment, outboundUnlessPulledDirectly(l), inboundUnlessFedDirectly(l), l.FunnelWindows,
		l.AcceptPartials, l.AutoPush,
		helpers.NullableInt64(l.SecondStageLoaderID), l.FedDirectly, l.PulledDirectly, l.HoldLoaded, l.DwellMinutes,
		l.BoardHidesIdle, l.BoardShowsAllParts, l.NoClearPartials, l.StationUID, drains[0], drains[1], drains[2], drains[3],
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("create loader %q: %w", l.Name, err)
	}
	return id, nil
}

// inboundUnlessFedDirectly is the inbound source a write stores: blank for a
// loader fed directly, whatever the caller left in the field, so the two can
// never disagree on disk.
func inboundUnlessFedDirectly(l Loader) string {
	if l.FedDirectly {
		return ""
	}
	return l.InboundSource
}

// outboundUnlessPulledDirectly is the outbound destination a write stores:
// blank for a loader whose finished carts the process pulls straight off its
// windows, whatever the caller left in the field.
func outboundUnlessPulledDirectly(l Loader) string {
	if l.PulledDirectly {
		return ""
	}
	return l.OutboundDest
}

// GetLoader returns the loader by id, or (nil, nil) if absent.
func GetLoader(db *sql.DB, id int64) (*Loader, error) {
	l, err := scanLoader(db.QueryRow(`SELECT `+loaderCols+` FROM bin_loaders WHERE id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get loader %d: %w", id, err)
	}
	return &l, nil
}

// GetLoaderByName returns the loader named (name, role), or (nil, nil) if absent.
// (name, role) is the seed idempotency key now that identity is the
// surrogate id: a re-run finds the existing loader by its stable operator-facing name
// rather than the dropped core_node_name.
func GetLoaderByName(db *sql.DB, name, role string) (*Loader, error) {
	l, err := scanLoader(db.QueryRow(`SELECT `+loaderCols+` FROM bin_loaders WHERE name=$1 AND role=$2`, name, role))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get loader by name %s/%s: %w", name, role, err)
	}
	return &l, nil
}

// ListLoaders returns every ACTIVE loader (archived_at IS NULL), ordered by name. This
// is the config enumeration the downward sync (BuildLoaderInfos) and demand derivation
// (BuildDemandRegistryFromAggregate) consume, so a soft-deleted loader stops driving the
// plant. Analytics that must include retired loaders read bin_uop_ledger (the stamped
// loader_id survives), not this.
func ListLoaders(db *sql.DB) ([]Loader, error) {
	rows, err := db.Query(`SELECT ` + loaderCols + ` FROM bin_loaders WHERE archived_at IS NULL ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list loaders: %w", err)
	}
	defer rows.Close()
	var out []Loader
	for rows.Next() {
		l, err := scanLoader(rows)
		if err != nil {
			return nil, fmt.Errorf("scan loader: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// UpdateLoader updates the editable fields and bumps config_gen. The surrogate id and
// role are the fixed identity and are not updated here.
func UpdateLoader(db *sql.DB, l Loader) error {
	drains := l.Drains.columns()
	res, err := db.Exec(`
		UPDATE bin_loaders SET name=$1, layout=$2, replenishment=$3,
			outbound_dest=$4, inbound_source=$5, funnel_windows=$6,
			accept_partials=$7, auto_push=$8,
			second_stage_loader_id=$9, fed_directly=$10, pulled_directly=$11,
			hold_loaded=$12, dwell_minutes=$13,
			board_hides_idle=$14, board_shows_all_parts=$15, no_clear_partials=$16, station_uid=$17,
			drains_empty=$18, drains_tops_bottoms=$19, drains_leftover=$20, drains_unverified=$21,
			config_gen=config_gen+1, updated_at=NOW()
		WHERE id=$22`,
		l.Name, l.Layout, l.Replenishment, outboundUnlessPulledDirectly(l), inboundUnlessFedDirectly(l), l.FunnelWindows,
		l.AcceptPartials, l.AutoPush,
		helpers.NullableInt64(l.SecondStageLoaderID), l.FedDirectly, l.PulledDirectly, l.HoldLoaded, l.DwellMinutes,
		l.BoardHidesIdle, l.BoardShowsAllParts, l.NoClearPartials, l.StationUID, drains[0], drains[1], drains[2], drains[3], l.ID)
	if err != nil {
		return fmt.Errorf("update loader %d: %w", l.ID, err)
	}
	return requireOne(res, "update loader", l.ID)
}

// DeleteLoader SOFT-deletes a loader: it sets archived_at instead of removing the row,
// so the stamped bin_uop_ledger history (loader_id is non-cascading) survives a retired
// loader — the whole reason the cascade was removed (6 reviewers flagged it). The
// homes/payloads rows are left intact (a hard DELETE would have cascaded them away).
// Active reads (ListLoaders) filter on archived_at IS NULL, so an archived loader stops
// syncing to Edge and driving demand; analytics read bin_uop_ledger, which is preserved.
// Idempotent: re-archiving just re-stamps archived_at. The next downward sync drops
// the loader from the Edge cache because ListLoaders no longer returns it.
//
// A soft-retire + recreate now lands cleanly: identity is the surrogate id, so a
// replacement loader gets a fresh id and never collides with the archived one (the
// old UNIQUE(core_node_name, role) that used to block this is gone).
func DeleteLoader(db *sql.DB, id int64) error {
	res, err := db.Exec(`UPDATE bin_loaders SET archived_at=NOW(), config_gen=config_gen+1, updated_at=NOW() WHERE id=$1`, id)
	if err != nil {
		return fmt.Errorf("archive loader %d: %w", id, err)
	}
	return requireOne(res, "archive loader", id)
}

// UpsertHome assigns (or replaces) the payload at a dedicated position. The
// global UNIQUE(position_node_id) means a position belongs to exactly one loader
// and carries one payload; ON CONFLICT moves/relabels it. Bumps config_gen.
//
// Same payload on a second position is allowed (D1) — there is deliberately no
// UNIQUE(loader_id, payload_code) — two homes for a high-runner is legitimate.
func UpsertHome(db *sql.DB, h Home) error {
	// A blank kind normalises to HOME: every legacy/zero-value caller creates a home
	// position, and a BUFFER slot is written with an explicit kind. Pinning it here
	// keeps the NOT NULL/CHECK column satisfied without touching every caller.
	kind := h.Kind
	if kind == "" {
		kind = HomeKindHome
	}
	// sort_order is set on INSERT (append position) but deliberately NOT in the
	// ON CONFLICT SET — re-assigning a position's payload must preserve its place
	// in the order; only SetHomeOrder rewrites it. home_kind IS in the SET so
	// dragging a member between the Positions and Buffer zones re-kinds it.
	_, err := db.Exec(`
		INSERT INTO bin_loader_homes (loader_id, position_node_id, payload_code, home_kind, uop_threshold, sort_order)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (position_node_id) DO UPDATE SET
			loader_id=EXCLUDED.loader_id, payload_code=EXCLUDED.payload_code,
			home_kind=EXCLUDED.home_kind, uop_threshold=EXCLUDED.uop_threshold`,
		h.LoaderID, h.PositionNodeID, h.PayloadCode, kind, h.UOPThreshold, h.SortOrder)
	if err != nil {
		return fmt.Errorf("upsert home pos=%d: %w", h.PositionNodeID, err)
	}
	return bumpGen(db, h.LoaderID)
}

// SetHomeOrder rewrites sort_order for a loader's positions to match the given
// node-id sequence (index = order). Positions not in the list are left
// untouched. Bumps config_gen. Used by the grid-drag reorder.
func SetHomeOrder(db *sql.DB, loaderID int64, orderedNodeIDs []int64) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("reorder homes loader=%d: begin: %w", loaderID, err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	for i, nodeID := range orderedNodeIDs {
		if _, err := tx.Exec(`UPDATE bin_loader_homes SET sort_order=$1 WHERE loader_id=$2 AND position_node_id=$3`,
			i, loaderID, nodeID); err != nil {
			return fmt.Errorf("reorder home pos=%d: %w", nodeID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("reorder homes loader=%d: commit: %w", loaderID, err)
	}
	return bumpGen(db, loaderID)
}

// RemoveHome clears a position assignment and bumps config_gen.
func RemoveHome(db *sql.DB, loaderID, positionNodeID int64) error {
	if _, err := db.Exec(`DELETE FROM bin_loader_homes WHERE loader_id=$1 AND position_node_id=$2`, loaderID, positionNodeID); err != nil {
		return fmt.Errorf("remove home pos=%d: %w", positionNodeID, err)
	}
	return bumpGen(db, loaderID)
}

// ListHomes returns a loader's positions in operator-defined order (sort_order,
// then position node id as a stable tiebreak).
func ListHomes(db *sql.DB, loaderID int64) ([]Home, error) {
	rows, err := db.Query(`SELECT loader_id, position_node_id, payload_code, home_kind, uop_threshold, sort_order
		FROM bin_loader_homes WHERE loader_id=$1 ORDER BY sort_order, position_node_id`, loaderID)
	if err != nil {
		return nil, fmt.Errorf("list homes loader=%d: %w", loaderID, err)
	}
	defer rows.Close()
	var out []Home
	for rows.Next() {
		var h Home
		if err := rows.Scan(&h.LoaderID, &h.PositionNodeID, &h.PayloadCode, &h.Kind, &h.UOPThreshold, &h.SortOrder); err != nil {
			return nil, fmt.Errorf("scan home: %w", err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// GetHomeByPositionNode returns the dedicated-position home row for a node, or
// (nil, nil) if the node is not a loader position. The global
// UNIQUE(position_node_id) guarantees at most one match, so this resolves a
// physical node to its owning loader + the part pinned there — the Core-side
// counterpart to the Edge's LoaderForNode.
func GetHomeByPositionNode(db *sql.DB, positionNodeID int64) (*Home, error) {
	var h Home
	err := db.QueryRow(`SELECT loader_id, position_node_id, payload_code, home_kind, uop_threshold, sort_order
		FROM bin_loader_homes WHERE position_node_id=$1`, positionNodeID).
		Scan(&h.LoaderID, &h.PositionNodeID, &h.PayloadCode, &h.Kind, &h.UOPThreshold, &h.SortOrder)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get home by position node %d: %w", positionNodeID, err)
	}
	return &h, nil
}

// GetHomeAndLayoutByPositionNode is GetHomeByPositionNode with its loader's
// layout, in one statement: the source finder's loader tier decides from the
// layout whether to rank a pool (dedicated) or fall through (a shared window),
// and a part named at a window paid a second read for that answer. A home whose
// loader row is gone reads layout "", which the tier does not rank.
func GetHomeAndLayoutByPositionNode(db *sql.DB, positionNodeID int64) (*Home, string, error) {
	var h Home
	var layout string
	err := db.QueryRow(`SELECT h.loader_id, h.position_node_id, h.payload_code, h.home_kind,
			h.uop_threshold, h.sort_order, COALESCE(l.layout, '')
		FROM bin_loader_homes h LEFT JOIN bin_loaders l ON l.id = h.loader_id
		WHERE h.position_node_id=$1`, positionNodeID).
		Scan(&h.LoaderID, &h.PositionNodeID, &h.PayloadCode, &h.Kind, &h.UOPThreshold, &h.SortOrder, &layout)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("get home and layout by position node %d: %w", positionNodeID, err)
	}
	return &h, layout, nil
}

// GetHomeCarriersByPositionNode is GetHomeByPositionNode with the carrier types
// an empty bound for this window may be, in one statement: the source finder's
// type derivation for a loader that has declared no carrier mix.
//
// THE PAYLOADS ARE THE WINDOW'S: its pinned payload when it has one, otherwise
// every payload the loader stages (bin_loader_payloads). THE CARRIERS ARE THE
// UNION of the types those payloads may ride (payload_bin_types) — the same rows
// helpers.PayloadBinTypeRuleArm judges a sourced bin by, read the same way.
//
// carriers is NIL — any carrier — when the window stages no payload, or when any
// one of its payloads has no rows: that payload constrains nothing (the sparse
// table, see PayloadBinTypeRuleArm), so a carrier of any type is one the loader
// can fill. No home is (nil, nil, nil).
//
// One row per carrier code, the home's columns repeated, and one row with a NULL
// code when there are none — rows rather than an array so the scan needs nothing
// beyond database/sql.
func GetHomeCarriersByPositionNode(db *sql.DB, positionNodeID int64) (*Home, []string, error) {
	rows, err := db.Query(`
		WITH h AS (
		  SELECT loader_id, position_node_id, payload_code, home_kind, uop_threshold, sort_order
		  FROM bin_loader_homes WHERE position_node_id = $1
		), p AS (
		  SELECT h.payload_code AS code FROM h WHERE h.payload_code <> ''
		  UNION
		  SELECT lp.payload_code FROM bin_loader_payloads lp JOIN h ON lp.loader_id = h.loader_id
		  WHERE h.payload_code = ''
		), c AS (
		  SELECT DISTINCT bt.code FROM p
		  JOIN payloads pl ON pl.code = p.code
		  JOIN payload_bin_types pbt ON pbt.payload_id = pl.id
		  JOIN bin_types bt ON bt.id = pbt.bin_type_id
		)
		SELECT h.loader_id, h.position_node_id, h.payload_code, h.home_kind, h.uop_threshold, h.sort_order,
		  NOT EXISTS (SELECT 1 FROM p)
		    OR EXISTS (SELECT 1 FROM p WHERE NOT EXISTS (
		      SELECT 1 FROM payload_bin_types pbt JOIN payloads pl ON pl.id = pbt.payload_id
		      WHERE pl.code = p.code)),
		  c.code
		FROM h LEFT JOIN c ON true
		ORDER BY c.code`, positionNodeID)
	if err != nil {
		return nil, nil, fmt.Errorf("get home carriers by position node %d: %w", positionNodeID, err)
	}
	defer rows.Close()
	var home *Home
	var carriers []string
	anyCarrier := false
	for rows.Next() {
		var h Home
		var code sql.NullString
		if err := rows.Scan(&h.LoaderID, &h.PositionNodeID, &h.PayloadCode, &h.Kind, &h.UOPThreshold, &h.SortOrder,
			&anyCarrier, &code); err != nil {
			return nil, nil, fmt.Errorf("scan home carriers for position node %d: %w", positionNodeID, err)
		}
		if home == nil {
			home = &h
		}
		if code.Valid {
			carriers = append(carriers, code.String)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("get home carriers by position node %d: %w", positionNodeID, err)
	}
	if anyCarrier {
		carriers = nil
	}
	return home, carriers, nil
}

// UpsertPayload adds or updates an allowed payload on a shared_window loader.
// Bumps config_gen.
func UpsertPayload(db *sql.DB, p Payload) error {
	_, err := db.Exec(`
		INSERT INTO bin_loader_payloads (loader_id, payload_code, uop_threshold)
		VALUES ($1,$2,$3)
		ON CONFLICT (loader_id, payload_code) DO UPDATE SET
			uop_threshold=EXCLUDED.uop_threshold`,
		p.LoaderID, p.PayloadCode, p.UOPThreshold)
	if err != nil {
		return fmt.Errorf("upsert payload %s/loader=%d: %w", p.PayloadCode, p.LoaderID, err)
	}
	return bumpGen(db, p.LoaderID)
}

// RemovePayload drops an allowed payload and bumps config_gen.
func RemovePayload(db *sql.DB, loaderID int64, payloadCode string) error {
	if _, err := db.Exec(`DELETE FROM bin_loader_payloads WHERE loader_id=$1 AND payload_code=$2`, loaderID, payloadCode); err != nil {
		return fmt.Errorf("remove payload %s/loader=%d: %w", payloadCode, loaderID, err)
	}
	return bumpGen(db, loaderID)
}

// ListPayloads returns a loader's allowed payload set, ordered by code.
func ListPayloads(db *sql.DB, loaderID int64) ([]Payload, error) {
	rows, err := db.Query(`SELECT loader_id, payload_code, uop_threshold
		FROM bin_loader_payloads WHERE loader_id=$1 ORDER BY payload_code`, loaderID)
	if err != nil {
		return nil, fmt.Errorf("list payloads loader=%d: %w", loaderID, err)
	}
	defer rows.Close()
	var out []Payload
	for rows.Next() {
		var p Payload
		if err := rows.Scan(&p.LoaderID, &p.PayloadCode, &p.UOPThreshold); err != nil {
			return nil, fmt.Errorf("scan payload: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Quota is one line of a loader's declared carrier mix: how many carriers of a
// bin type it wants on hand.
//
// INTENT, and a PREFERENCE rather than a cap. never-2N still bounds how many
// carriers exist at a loader — in flight plus resident must not exceed the
// window count — and the quota only decides WHICH type to fetch next inside
// that bound. Made a cap, this would move the counting into the seam the
// 2026-07-31 over-ordering incident was about; as a preference the seam counts
// exactly as it does today.
//
// A total below the window count is legitimate and had no expression before:
// "four carriers at a five-window loader" is a thing an operator can now say. A
// total above it is bounded by the windows and never over-fetches.
type Quota struct {
	LoaderID    int64  `json:"loader_id"`
	BinTypeID   int64  `json:"bin_type_id"`
	BinTypeCode string `json:"bin_type_code"`
	Want        int    `json:"want"`
}

// UpsertQuota sets how many carriers of one bin type a loader wants, and bumps
// config_gen. The quota stays on Core (dispatch's finder reads it); it is not on
// the loader wire. want=0 is a legitimate value meaning "none of this type";
// RemoveQuota is how a line is dropped entirely.
func UpsertQuota(db *sql.DB, q Quota) error {
	_, err := db.Exec(`
		INSERT INTO bin_loader_quotas (loader_id, bin_type_id, want)
		VALUES ($1,$2,$3)
		ON CONFLICT (loader_id, bin_type_id) DO UPDATE SET want=EXCLUDED.want`,
		q.LoaderID, q.BinTypeID, q.Want)
	if err != nil {
		return fmt.Errorf("upsert quota bin_type=%d/loader=%d: %w", q.BinTypeID, q.LoaderID, err)
	}
	return bumpGen(db, q.LoaderID)
}

// RemoveQuota drops one line of the mix and bumps config_gen.
func RemoveQuota(db *sql.DB, loaderID, binTypeID int64) error {
	if _, err := db.Exec(`DELETE FROM bin_loader_quotas WHERE loader_id=$1 AND bin_type_id=$2`, loaderID, binTypeID); err != nil {
		return fmt.Errorf("remove quota bin_type=%d/loader=%d: %w", binTypeID, loaderID, err)
	}
	return bumpGen(db, loaderID)
}

// ListQuotas returns a loader's declared carrier mix with the bin-type CODES
// joined on, because the code is what dispatch's finder fetches by and what a
// person reads — the id is a local key.
func ListQuotas(db *sql.DB, loaderID int64) ([]Quota, error) {
	rows, err := db.Query(`SELECT q.loader_id, q.bin_type_id, bt.code, q.want
		FROM bin_loader_quotas q JOIN bin_types bt ON bt.id = q.bin_type_id
		WHERE q.loader_id=$1 ORDER BY bt.code`, loaderID)
	if err != nil {
		return nil, fmt.Errorf("list quotas loader=%d: %w", loaderID, err)
	}
	defer rows.Close()
	var out []Quota
	for rows.Next() {
		var q Quota
		if err := rows.Scan(&q.LoaderID, &q.BinTypeID, &q.BinTypeCode, &q.Want); err != nil {
			return nil, fmt.Errorf("scan quota: %w", err)
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// SetHomeBinTypes replaces what a window can PHYSICALLY take with the given set
// of bin-type ids. An EMPTY set means the window takes anything, which is what
// every window does today and what every window keeps doing until somebody says
// otherwise.
//
// Physical, and therefore per window rather than per loader: a slot either fits
// a carrier or it does not, and that is a fact about the floor. When the floor
// is rebuilt somebody edits this; Shingo does not model why.
//
// Keyed on the position node alone — bin_loader_homes is UNIQUE on it, one
// loader per member node, so the node identifies the window by itself.
func SetHomeBinTypes(db *sql.DB, loaderID, positionNodeID int64, binTypeIDs []int64) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin set home bin types: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM bin_loader_home_bin_types WHERE position_node_id=$1`, positionNodeID); err != nil {
		return fmt.Errorf("clear home bin types node=%d: %w", positionNodeID, err)
	}
	for _, id := range binTypeIDs {
		if _, err := tx.Exec(`INSERT INTO bin_loader_home_bin_types (position_node_id, bin_type_id) VALUES ($1,$2)`,
			positionNodeID, id); err != nil {
			return fmt.Errorf("add home bin type %d node=%d: %w", id, positionNodeID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit set home bin types node=%d: %w", positionNodeID, err)
	}
	return bumpGen(db, loaderID)
}

// ListHomeBinTypes returns each window's capability set as bin-type CODES,
// keyed by position node id. A window absent from the map takes anything.
func ListHomeBinTypes(db *sql.DB, loaderID int64) (map[int64][]string, error) {
	rows, err := db.Query(`SELECT t.position_node_id, bt.code
		FROM bin_loader_home_bin_types t
		JOIN bin_types bt ON bt.id = t.bin_type_id
		JOIN bin_loader_homes h ON h.position_node_id = t.position_node_id
		WHERE h.loader_id=$1
		ORDER BY t.position_node_id, bt.code`, loaderID)
	if err != nil {
		return nil, fmt.Errorf("list home bin types loader=%d: %w", loaderID, err)
	}
	defer rows.Close()
	out := map[int64][]string{}
	for rows.Next() {
		var nodeID int64
		var code string
		if err := rows.Scan(&nodeID, &code); err != nil {
			return nil, fmt.Errorf("scan home bin type: %w", err)
		}
		out[nodeID] = append(out[nodeID], code)
	}
	return out, rows.Err()
}

// GetConfig assembles a loader with its homes and payloads, or (nil, nil) if the
// loader is absent.
func GetConfig(db *sql.DB, id int64) (*Config, error) {
	l, err := GetLoader(db, id)
	if err != nil || l == nil {
		return nil, err
	}
	homes, err := ListHomes(db, id)
	if err != nil {
		return nil, err
	}
	payloads, err := ListPayloads(db, id)
	if err != nil {
		return nil, err
	}
	return &Config{Loader: *l, Homes: homes, Payloads: payloads}, nil
}

// MemberNodeNames maps a loader's member position node ids to their node names,
// in one query.
//
// The alternative — walking a loader's homes and resolving each id separately —
// costs a query per window, on the downward config sync (BuildLoaderInfos),
// the demand derivation, and a decision that runs every time a loop drops
// below its threshold (dispatch/loader_replenish.go). All three use this.
//
// A home whose node has vanished is simply absent from the map, matching the
// sync's disposition: skip the member rather than fail the whole answer.
func MemberNodeNames(db *sql.DB, loaderID int64) (map[int64]string, error) {
	rows, err := db.Query(`
		SELECT h.position_node_id, n.name
		FROM bin_loader_homes h JOIN nodes n ON n.id = h.position_node_id
		WHERE h.loader_id = $1`, loaderID)
	if err != nil {
		return nil, fmt.Errorf("member node names loader=%d: %w", loaderID, err)
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, fmt.Errorf("scan member node name: %w", err)
		}
		out[id] = name
	}
	return out, rows.Err()
}

func bumpGen(db *sql.DB, loaderID int64) error {
	if _, err := db.Exec(`UPDATE bin_loaders SET config_gen=config_gen+1, updated_at=NOW() WHERE id=$1`, loaderID); err != nil {
		return fmt.Errorf("bump config_gen loader %d: %w", loaderID, err)
	}
	return nil
}

func requireOne(res sql.Result, op string, id int64) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s %d: rows affected: %w", op, id, err)
	}
	if n == 0 {
		return fmt.Errorf("%s %d: no such row", op, id)
	}
	return nil
}
