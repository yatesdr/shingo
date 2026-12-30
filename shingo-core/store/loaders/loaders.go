// Package loaders holds Core's bin-loader aggregate: bin_loaders,
// bin_loader_homes, bin_loader_payloads and bin_loader_quotas. A loader's
// identity and its per-position and per-payload replenishment settings live
// here; the Edge caches the aggregate (core_loaders) from the node-list sync
// and resolves loaders from it. Free functions over *sql.DB; the root store
// keeps one-line delegate methods on *store.DB (store/loaders.go).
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

// Key mints a loader's wire and identity token from its surrogate id,
// "loader:<id>". The prefix keeps it apart from every node name; it carries no
// plant prefix, since loaders are not federated across plants. Core mints it;
// the Edge takes it off the wire (LoaderInfo.LoaderKey) and should never
// derive it.
func Key(id int64) string { return "loader:" + strconv.FormatInt(id, 10) }

// The loader vocabularies, spelled once in protocol because they cross the wire
// and the Edge reads the same values (shingo-edge/domain). layout is
// shared_window or dedicated_positions; role is produce or consume;
// replenishment is operator (the crew stages and clears at the board) or
// threshold (UOP threshold replenishment). An unloader is operator: the
// service refuses threshold on a consume loader (service.ErrConsumeThreshold).
const (
	RoleProduce = string(protocol.ClaimRoleProduce)
	RoleConsume = string(protocol.ClaimRoleConsume)

	LayoutSharedWindow       = protocol.LoaderLayoutSharedWindow
	LayoutDedicatedPositions = protocol.LoaderLayoutDedicatedPositions

	ReplenishmentOperator  = protocol.LoaderReplenishmentOperator
	ReplenishmentThreshold = protocol.LoaderReplenishmentThreshold

	// home_kind tells a dedicated loader's members apart: a HOME is a position
	// the cell binds to (a payload assigned, or blank until one is); a BUFFER is
	// a kept-partial slot with no pinned payload. Home.InSourcePool says which
	// members the source finder ranks.
	HomeKindHome   = protocol.LoaderHomeKindHome
	HomeKindBuffer = protocol.LoaderHomeKindBuffer
)

// Loader is the aggregate root: a bin loader (produce) or unloader (consume).
// Every config-affecting write bumps bin_loaders.config_gen, which no Go field
// carries and no reader in this tree reads.
type Loader struct {
	ID            int64      `json:"id"`
	Name          string     `json:"name"`
	Role          string     `json:"role"`
	Layout        string     `json:"layout"`
	Replenishment string     `json:"replenishment"`
	OutboundDest  string     `json:"outbound_dest"`
	InboundSource string     `json:"inbound_source"`
	ArchivedAt    *time.Time `json:"archived_at,omitempty"` // soft-delete marker; nil = active
	// FunnelWindows restricts a shared-window loader to one window at a time:
	// inbound empties all go to its first window on a budget of 1, instead of
	// one per window on a budget of the window count. A setting per loader, not
	// per plant. Stated as the restriction so that false (the Go zero value,
	// the column default, what an older Core leaves off the wire) means spread.
	// Dedicated-position loaders ignore it: their positions never share a
	// budget.
	FunnelWindows bool `json:"funnel_windows"`

	// AcceptPartials lets an unloader be fed a partly drained carrier. Without
	// it a consume loader's windows are drain windows and the source finder
	// hands them full carriers (plan.Finder's requiresFullCarrier). Consume
	// only: the service refuses it on a produce loader. False (the column
	// default, the Go zero value, what a client omitting the field sends) keeps
	// the full-carrier rule.
	AcceptPartials bool `json:"accept_partials"`

	// AutoPush lets an unloader re-pull its next full when a CLEAR, a PUSH
	// EMPTY or its own empty-out landing frees a window; the Edge acts on it,
	// so it is carried on LoaderInfo. Consume only; the service refuses it on
	// a produce loader. False (the default, and what a client omitting it
	// sends) leaves the unloader off.
	AutoPush bool `json:"auto_push"`

	// FedDirectly says the process works this station directly, fed straight by
	// the process rather than from an inbound source. When it is set
	// InboundSource is stored blank (inboundUnlessFedDirectly), which is what
	// every reader, the Edge on LoaderInfo included, keys on; the column makes a
	// blank source a choice rather than a slot nobody filled. False for a new
	// loader.
	FedDirectly bool `json:"fed_directly"`

	// PulledDirectly is FedDirectly's outbound mirror, on any loader but a
	// two-stage unloader's stage 1: the process pulls the carriers it finishes
	// straight off its windows, so they are not sent anywhere, and OutboundDest
	// is stored blank. On a pair's stage 2 Core also makes the windows a group
	// a line can name as its source, and the empty finders hand that group's
	// finished carts to a request naming it; any other loader's windows are
	// named as they stand. FALSE for every loader until a plant turns it on.
	PulledDirectly bool `json:"pulled_directly"`

	// HoldLoaded: a produce loader's toggle - a bin loaded at one of its
	// windows holds until the operator pushes it (or the dwell expires), so the
	// load can finish before an order takes the cart away. FALSE holds nothing:
	// the cart may go as soon as it is loaded.
	HoldLoaded bool `json:"hold_loaded"`

	// DwellMinutes is HoldLoaded's safety net: the minutes a loaded cart
	// stays held when nobody pushes. The default is DefaultDwellMinutes; the
	// dwell is the loader's, because the hold is the loader's way of working.
	DwellMinutes int `json:"dwell_minutes"`

	// BoardHidesIdle: the station's Edge board leaves off a card or home
	// with nothing to do, and says how many it left off. An operator-ordered
	// station still shows an empty spot, since that is where the operator orders
	// the next empty. A new station takes it from its replenishment (on for
	// threshold; service boardDefaults).
	BoardHidesIdle bool `json:"board_hides_idle"`

	// BoardShowsAllParts: the board lists every part the station takes, with
	// the ones a running style needs marked ACTIVE and sorted first, rather
	// than only the running style's parts. A new station takes it from its
	// replenishment (on for operator; service boardDefaults).
	BoardShowsAllParts bool `json:"board_shows_all_parts"`

	// NoClearPartials turns off a dedicated loader's "Clear partials": the
	// board does not ask a driver to pull a home's full so that a buffer partial
	// of its part can go home (the section and its cards are not drawn), and the
	// home clear's door refuses (engine.ClearLoaderHome). The buffer's partials
	// stay in the source pool (Home.InSourcePool). Stated as the restriction, as
	// FunnelWindows is, so false (the column default, the Go zero value, what a
	// client or an older Core leaves off) is the clear every loader has.
	NoClearPartials bool `json:"no_clear_partials"`

	// StationUID names the Edge that works this loader by its
	// edge_registry.station_uid: that Edge makes the station's operator screen
	// and keeps its windows on it, and every other Edge takes nothing of it.
	// Carried as LoaderInfo.EdgeStationUID, with the Edge's display name beside
	// it. Blank (the column default, the Go zero value, what a client omitting
	// it sends) picks no Edge. The service checks a newly picked uid against
	// the registry (LoaderService.checkEdge); nothing here does.
	StationUID string `json:"station_uid"`

	// Drains is what an unloader pulls from its inbound source beside its
	// fulls (DrainStates). Empty, the default, drains nothing. Where a box may
	// be on is the service's (LoaderService.checkDrains); the pull is
	// dispatch.DrainLoader. Not on LoaderInfo: the Edge is not told.
	Drains DrainStates `json:"drain_states"`

	// SecondStageLoaderID links the stage-1 half of a two-stage unloader to its
	// stage 2, so the two are set up, shown and edited as one unloader. Set on the
	// stage-1 row only; NULL on every other loader. Each stage still runs as its
	// own loader; the Edge learns only that a stage 1 leaves its carts bare
	// (LoaderInfo.LeavesBare), and Core's CLEAR stamps each cart's own marker.
	SecondStageLoaderID *int64 `json:"second_stage_loader_id"`

	// GroupNodeID is the node group Core makes and keeps for this loader
	// (bin_loaders.group_node_id), known by this id rather than its name, so a
	// rename on either side keeps it. A two-stage pair's stages each name their
	// own. nil: Core keeps no group for it. SetGroup writes it; CreateLoader and
	// the full-row UpdateLoader the page's saves go through leave it. Not on
	// LoaderInfo: the Edge keys positions by their bare names.
	GroupNodeID *int64 `json:"group_node_id"`
}

// TakesBareSQL is "some live stage 1 names this loader as its second stage"
// over the bin_loaders row aliased alias: LoaderInfo.TakesBare's fact, in SQL.
func TakesBareSQL(alias string) string {
	return `EXISTS (SELECT 1 FROM bin_loaders s1 WHERE s1.second_stage_loader_id = ` + alias +
		`.id AND s1.archived_at IS NULL)`
}

// ActsAsUnloaderSQL is "this loader's windows act as an unloader's" over the
// bin_loaders row aliased alias: a consume loader, or a two-stage unloader's
// stage 2, which is produce and still sends the carts it finishes to its
// outbound destination as empties. The Edge's twin is Loader.ActsAsUnloader.
func ActsAsUnloaderSQL(alias string) string {
	return `(` + alias + `.role = '` + RoleConsume + `' OR ` + TakesBareSQL(alias) + `)`
}

// Home is one loader position and the one payload pinned there. The global
// UNIQUE(position_node_id) gives a position one loader and one payload.
// PIN: TestHomeOnePayloadPerPosition
type Home struct {
	LoaderID       int64  `json:"loader_id"`
	PositionNodeID int64  `json:"position_node_id"`
	PayloadCode    string `json:"payload_code"`
	Kind           string `json:"home_kind"` // HomeKindHome | HomeKindBuffer; "" normalises to home
	UOPThreshold   int    `json:"uop_threshold"`
	SortOrder      int    `json:"sort_order"`
}

// InSourcePool reports whether this member's bins belong in the loader's source
// candidate pool: a buffer slot (it holds kept partials) and a pinned home do;
// an unpinned home (dragged in, no payload yet) does not, so a bin parked on a
// half-set-up position is not sourced. It keys on home_kind, not on the blank
// payload a buffer and an unassigned home share; UpsertHome stores a blank kind
// as home.
func (h Home) InSourcePool() bool {
	return h.Kind == HomeKindBuffer || h.PayloadCode != ""
}

// Payload is one entry in a shared_window loader's allowed set.
type Payload struct {
	LoaderID     int64  `json:"loader_id"`
	PayloadCode  string `json:"payload_code"`
	UOPThreshold int    `json:"uop_threshold"`
}

// Config bundles a loader with its positions (dedicated_positions) and its
// payload set (shared_window), as GetConfig reads them.
type Config struct {
	Loader   Loader    `json:"loader"`
	Homes    []Home    `json:"homes"`
	Payloads []Payload `json:"payloads"`
}

// DefaultDwellMinutes is the dwell of a hold that has none of its own: a
// loader saved without one (service.LoaderService.Update), and a held cart
// with no loader home under it (bins.ExpiredHoldLocks). Migration v194's
// column default is the same 5.
const DefaultDwellMinutes = 5

// loaderCols is every loader read's column list.
const loaderCols = `id, name, role, layout, replenishment, outbound_dest, inbound_source, archived_at, funnel_windows, accept_partials, auto_push, second_stage_loader_id, fed_directly, pulled_directly, hold_loaded, dwell_minutes, board_hides_idle, board_shows_all_parts, no_clear_partials, station_uid, ` + drainCols + `, group_node_id`

// drainCols are the four drain boxes, in Drainable's order, for every read and
// both writes.
const drainCols = `drains_empty, drains_tops_bottoms, drains_leftover, drains_unverified`

type scanner interface{ Scan(...any) error }

func scanLoader(s scanner) (Loader, error) {
	var l Loader
	var archivedAt sql.NullTime
	var secondStageID, groupID sql.NullInt64
	var drains [len(Drainable)]bool
	err := s.Scan(&l.ID, &l.Name, &l.Role, &l.Layout, &l.Replenishment,
		&l.OutboundDest, &l.InboundSource, &archivedAt, &l.FunnelWindows,
		&l.AcceptPartials, &l.AutoPush, &secondStageID, &l.FedDirectly, &l.PulledDirectly,
		&l.HoldLoaded, &l.DwellMinutes, &l.BoardHidesIdle, &l.BoardShowsAllParts, &l.NoClearPartials, &l.StationUID, &drains[0], &drains[1], &drains[2], &drains[3],
		&groupID)
	if archivedAt.Valid {
		l.ArchivedAt = &archivedAt.Time
	}
	if secondStageID.Valid {
		l.SecondStageLoaderID = &secondStageID.Int64
	}
	if groupID.Valid {
		l.GroupNodeID = &groupID.Int64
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
			second_stage_loader_id, fed_directly, pulled_directly,
			board_hides_idle, board_shows_all_parts, no_clear_partials, station_uid, `+drainCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20) RETURNING id`,
		l.Name, l.Role, l.Layout, l.Replenishment, outboundUnlessPulledDirectly(l), inboundUnlessFedDirectly(l), l.FunnelWindows,
		l.AcceptPartials, l.AutoPush,
		helpers.NullableInt64(l.SecondStageLoaderID), l.FedDirectly, l.PulledDirectly,
		l.BoardHidesIdle, l.BoardShowsAllParts, l.NoClearPartials, l.StationUID, drains[0], drains[1], drains[2], drains[3],
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("create loader %q: %w", l.Name, err)
	}
	return id, nil
}

// SetHoldLoaded writes the bin hold's toggle and dwell (v194's columns).
// A dedicated setter, not the base write, on the group column's pattern: the
// base write names only the columns every shape this build's tests write at
// carries, and those tests write loaders at shapes the down steps left, where
// v194's columns are gone.
func SetHoldLoaded(db *sql.DB, id int64, hold bool, dwell int) error {
	if dwell <= 0 {
		dwell = 5
	}
	res, err := db.Exec(`UPDATE bin_loaders SET hold_loaded=$1, dwell_minutes=$2,
		config_gen=config_gen+1, updated_at=NOW() WHERE id=$3`, hold, dwell, id)
	if err != nil {
		return fmt.Errorf("set hold loaded %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("set hold loaded: loader %d not found", id)
	}
	return nil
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

// GetLoaderByName returns the loader named (name, role), or (nil, nil) if
// absent: the key a re-run of the dev seed (cmd/seeddev) finds its loader by.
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

// ListLoaders returns every active loader (archived_at IS NULL), ordered by
// name. The downward sync (store.DB.BuildLoaderInfos) and the demand derivation
// read it, so an archived loader stops driving the plant. Analytics that must
// include archived loaders read bin_uop_ledger, whose stamped loader_id
// outlives them.
func ListLoaders(db helpers.RowsQuerier) ([]Loader, error) {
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
			board_hides_idle=$12, board_shows_all_parts=$13, no_clear_partials=$14, station_uid=$15,
			drains_empty=$16, drains_tops_bottoms=$17, drains_leftover=$18, drains_unverified=$19,
			config_gen=config_gen+1, updated_at=NOW()
		WHERE id=$20`,
		l.Name, l.Layout, l.Replenishment, outboundUnlessPulledDirectly(l), inboundUnlessFedDirectly(l), l.FunnelWindows,
		l.AcceptPartials, l.AutoPush,
		helpers.NullableInt64(l.SecondStageLoaderID), l.FedDirectly, l.PulledDirectly,
		l.BoardHidesIdle, l.BoardShowsAllParts, l.NoClearPartials, l.StationUID, drains[0], drains[1], drains[2], drains[3], l.ID)
	if err != nil {
		return fmt.Errorf("update loader %d: %w", l.ID, err)
	}
	return requireOne(res, "update loader", l.ID)
}

// SetGroup records groupID as the node group Core keeps for the loader
// (group_node_id), or with nil records none; Loader.GroupNodeID says who else
// writes the column. Bumps config_gen, as every config-affecting write does.
func SetGroup(db *sql.DB, loaderID int64, groupID *int64) error {
	res, err := db.Exec(`UPDATE bin_loaders SET group_node_id=$1, config_gen=config_gen+1, updated_at=NOW() WHERE id=$2`,
		helpers.NullableInt64(groupID), loaderID)
	if err != nil {
		return fmt.Errorf("set loader %d's group: %w", loaderID, err)
	}
	return requireOne(res, "set loader group", loaderID)
}

// DeleteLoader archives a loader: it stamps archived_at and keeps the row, so
// the bin_uop_ledger history that names it (a non-cascading loader_id)
// survives. ListLoaders leaves an archived loader out, so it stops syncing to
// the Edge and driving demand. In the same statement it releases what the
// loader held: its positions (bin_loader_homes), part rows
// (bin_loader_payloads) and carrier mix (bin_loader_quotas), since readers find
// a position by its node without asking whether its loader is archived.
// Idempotent. A replacement loader gets a fresh id.
// PIN: TestApiDeleteLoader_ReleasesTheLoadersPositions
func DeleteLoader(db *sql.DB, id int64) error {
	res, err := db.Exec(`
		WITH homes AS (DELETE FROM bin_loader_homes WHERE loader_id = $1),
		     parts AS (DELETE FROM bin_loader_payloads WHERE loader_id = $1),
		     mix AS (DELETE FROM bin_loader_quotas WHERE loader_id = $1)
		UPDATE bin_loaders SET archived_at=NOW(), config_gen=config_gen+1, updated_at=NOW() WHERE id=$1`, id)
	if err != nil {
		return fmt.Errorf("archive loader %d: %w", id, err)
	}
	return requireOne(res, "archive loader", id)
}

// UpsertHome assigns (or replaces) the payload at a position. A position has one
// loader and one payload (Home), so ON CONFLICT moves or relabels it. One payload
// on two positions is allowed (no UNIQUE(loader_id, payload_code)): two homes for
// a high-runner. Bumps config_gen.
func UpsertHome(db *sql.DB, h Home) error {
	// A blank kind stores as home: a zero-value caller makes a home position,
	// and a buffer slot is written with its kind, so the NOT NULL/CHECK column
	// holds without every caller naming one.
	kind := h.Kind
	if kind == "" {
		kind = HomeKindHome
	}
	// sort_order is set on INSERT and left out of the ON CONFLICT SET, so a
	// re-assigned position keeps its place (SetHomeOrder rewrites it).
	// home_kind is in the SET, so a drag between the Positions and Buffer
	// zones re-kinds the member.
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
// physical node to its owning loader + the part assigned there — the Core-side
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

// WindowRules is what a live loader's window asks of a cart that is loaded or
// cleared there.
type WindowRules struct {
	Holds bool                  // the loader holds what it loads (hold_loaded)
	Trip  protocol.LoaderWindow // what the cart's trip out is decided by
}

// Unloads reports whether the window is worked as an unloader's: its fulls are
// cleared there (protocol.LoaderWindow.TripOut asks the same of it).
func (w *WindowRules) Unloads() bool {
	return w.Trip.TakesBare || w.Trip.Role == protocol.ClaimRoleConsume
}

// WindowRulesAt is the rules of the loader window at a node, in one read, nil
// where no live loader has the node for a window.
func WindowRulesAt(db *sql.DB, positionNodeID int64) (*WindowRules, error) {
	var w WindowRules
	err := db.QueryRow(`SELECT n.name, l.role, `+TakesBareSQL("l")+`, l.pulled_directly, l.layout = $2, l.outbound_dest, l.hold_loaded
		FROM bin_loader_homes h JOIN bin_loaders l ON l.id = h.loader_id JOIN nodes n ON n.id = h.position_node_id
		WHERE h.position_node_id=$1 AND l.archived_at IS NULL`, positionNodeID, LayoutDedicatedPositions).
		Scan(&w.Trip.Name, &w.Trip.Role, &w.Trip.TakesBare, &w.Trip.PulledDirectly, &w.Trip.Home, &w.Trip.Outbound, &w.Holds)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the loader window at node %d: %w", positionNodeID, err)
	}
	return &w, nil
}

// GetHomeAndLayoutByPositionNode is GetHomeByPositionNode with its loader's
// layout, in one statement: the source finder's loader tier decides from the
// layout whether to rank a pool (dedicated) or fall through (a shared window).
// A home whose loader row is gone reads layout "", which the tier does not
// rank.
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
// type derivation for a loader that declares no carrier mix. The payloads are
// the window's pinned one, else every payload the loader stages; the carriers
// are the union of the types those may ride (payload_bin_types, the rows
// helpers.PayloadBinTypeRuleArm judges a sourced bin by). carriers is nil (any
// carrier) when the window stages no payload or any of its payloads has no
// rows, since such a payload constrains nothing. No home is (nil, nil, nil).
// The statement returns one row per carrier code (a NULL code when none), so
// the scan needs nothing beyond database/sql.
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
// bin type it wants on hand. A preference, not a cap: never-2N bounds how many
// carriers are at a loader (in flight plus resident within the window count),
// and the quota decides which type to fetch next inside that bound, so the
// count that bounds over-ordering stays in one place. A total below the window
// count ("four carriers at a five-window loader") is legitimate; a total above
// it is bounded by the windows.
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

// MemberNodeNames maps a loader's member position node ids to their node names
// in one query, rather than one per window, for the downward sync
// (store.DB.BuildLoaderInfos), the demand derivation, the replenish decision
// (dispatch/loader_replenish.go) and the drain. A home whose node has vanished
// is absent from the map, so a caller skips the member rather than fail.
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
