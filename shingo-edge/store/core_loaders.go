package store

// Edge persistent cache of Core's bin_loaders aggregate. Written full-state on
// each node-list sync from NodeListResponse.Loaders; read by the aggregate
// LoaderStore. Persistent so an Edge reboot during a Core partition keeps loaders
// configured. Keyed by loader_key — the loader's surrogate identity token
// ("loader:<id>"). The loader has no node of its own (a multi-window loader spans
// many nodes), so only its members (positions/windows) carry real node names.

import (
	"database/sql"
	"fmt"
	"sort"

	"shingo/protocol"
	"shingo/shared/windoworder"
	"shingoedge/domain"
)

// CoreLoader is the cached read shape for one Core-owned loader, assembled with
// its positions (dedicated_positions) and/or payloads (shared_window).
type CoreLoader struct {
	LoaderKey     string // the loader IDENTITY token ("loader:<id>") — the cache key
	Role          string
	Name          string
	Layout        string
	Replenishment string
	OutboundDest  string
	InboundSource string
	// FunnelWindows: take one window at a time rather than spreading empties
	// across all of them. Synced from Core, which owns the setting; false (spread)
	// on a row written by a Core that predates the field, which is the behaviour
	// every loader had when it was a plant-wide config key.
	FunnelWindows bool
	// LeavesBare: this unloader is the stage-1 half of a two-stage unloader;
	// its CLEAR leaves the cart with no bin on it and Core stamps the cart's
	// own bare marker. Core owns it (a loader with second_stage_loader_id);
	// false is also what a row from a Core predating the field reads as.
	LeavesBare bool
	// TakesBare: this loader is the stage-2 half of a two-stage unloader, the
	// one some stage 1 names as its second stage (LeavesBare's mirror). Core
	// owns it; false is also what a row from a Core predating the field reads
	// as.
	TakesBare bool
	// AutoPush: a CLEAR, a PUSH EMPTY or this unloader's own empty-out landing
	// re-pulls its next full. Core owns it (bin_loaders.auto_push); false is
	// also what a row from a Core predating the field reads as.
	AutoPush bool
	// PulledDirectly: a loader, any but a stage 1, whose finished carts the
	// process pulls straight off its windows; the CLEAR there sends the cart
	// nowhere. Core owns it (bin_loaders.pulled_directly); false is also what a
	// row from a Core predating the field reads as.
	PulledDirectly bool
	// BoardHidesIdle / BoardShowsAllParts: how the station's board draws.
	// Core owns both (bin_loaders); display only.
	BoardHidesIdle     bool
	BoardShowsAllParts bool
	// NoClearPartials: a dedicated loader's Clear partials is off, so the
	// board offers no home clear. Core owns it (bin_loaders.no_clear_partials);
	// false, the clear, is also what a row from a Core predating the field
	// reads as.
	NoClearPartials bool
	// HoldLoaded: a stage-2 loader's loaded carts hold until the operator
	// pushes them or the dwell expires. Core owns it
	// (bin_loaders.hold_loaded); false is also what a row from a Core
	// predating the field reads as.
	HoldLoaded bool
	// DwellMinutes is HoldLoaded's safety net, in minutes. Core owns it; 0
	// reads as the default 5.
	DwellMinutes int
	// EdgeStationUID is the station uid of the Edge Core names to work this
	// loader, and EdgeDisplayName that Edge's name (bin_loaders.
	// edge_station_uid; v57). Blank, also what a row from a Core predating
	// the field reads as, names none.
	EdgeStationUID  string
	EdgeDisplayName string
	Positions       []CoreLoaderPosition
	Payloads        []CoreLoaderPayload
}

// BoardWindows is the cached loader's members a board works as tiles, in
// Core's order (domain.IsBoardWindow, the one rule): every window of a
// shared_window loader, every home of a dedicated one, never a buffer spot.
// "Make a screen" puts these on the new screen, and the loader gaps count
// them; the projected aggregate answers the same (Loader.BoardWindows).
func (l CoreLoader) BoardWindows() []string {
	var out []string
	for _, p := range l.Positions {
		if p.PositionNode != "" && domain.IsBoardWindow(domain.LoaderLayout(l.Layout), p.HomeKind) {
			out = append(out, p.PositionNode)
		}
	}
	return out
}

// CoreLoaderPosition is one home of a cached loader (position node NAME). For a
// dedicated loader it carries one payload; for a shared_window loader it is a
// window (no payload — the shared set lives in Payloads). Which it is, is the
// parent loader's Layout.
type CoreLoaderPosition struct {
	PositionNode string
	PayloadCode  string
	// HomeKind is 'home' | 'buffer', synced from Core (domain.Position.IsBuffer).
	HomeKind string
	// Ordinal is where the operator dragged this window, synced from Core.
	// Zero on every row means nothing was arranged (or the Core that sent it
	// predates the field), which falls through to a number-aware name sort.
	Ordinal int
}

// CoreLoaderPayload is one entry in a shared_window allowed set.
type CoreLoaderPayload struct {
	PayloadCode string
}

// ReplaceCoreLoaders fully replaces the cached Core loader config (full-state
// sync: delete all, re-insert) atomically. On any error the tx rolls back, so
// the previous last-known-good cache is preserved rather than half-written.
//
// Four facts Core's loader wire carried are not cached: the loader's config
// generation, each position's kind and window bin types, and the carrier mix.
// Nothing on the Edge reads them. Edge v27 dropped the position kind column
// and the two carrier-mix tables, and v60 the loader's config generation.
func (db *DB) ReplaceCoreLoaders(loaders []protocol.LoaderInfo) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, t := range []string{"core_loader_positions", "core_loader_payloads", "core_loaders"} {
		if _, err := tx.Exec("DELETE FROM " + t); err != nil {
			return fmt.Errorf("clear %s: %w", t, err)
		}
	}

	for _, l := range loaders {
		if _, err := tx.Exec(
			`INSERT INTO core_loaders (loader_key, role, name, layout, replenishment, outbound_dest, inbound_source, funnel_windows, leaves_bare, takes_bare, auto_push, pulled_directly, board_hides_idle, board_shows_all_parts, no_clear_partials, hold_loaded, dwell_minutes, edge_station_uid, edge_display_name, synced_at)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,datetime('now'))`,
			l.LoaderKey, l.Role, l.Name, l.Layout, l.Replenishment, l.OutboundDest, l.InboundSource, l.FunnelWindows,
			l.LeavesBare, l.TakesBare, l.AutoPush, l.PulledDirectly, l.BoardHidesIdle, l.BoardShowsAllParts, l.NoClearPartials,
			l.HoldLoaded, l.DwellMinutes, l.EdgeStationUID, l.EdgeDisplayName,
		); err != nil {
			return fmt.Errorf("insert core_loader %s/%s: %w", l.LoaderKey, l.Role, err)
		}
		for _, p := range l.Positions {
			if _, err := tx.Exec(
				`INSERT INTO core_loader_positions (loader_key, position_node, payload_code, home_kind, ordinal) VALUES (?,?,?,?,?)`,
				l.LoaderKey, p.CoreNodeName, p.PayloadCode, p.HomeKind, p.Ordinal,
			); err != nil {
				return fmt.Errorf("insert position %s: %w", p.CoreNodeName, err)
			}
		}
		for _, p := range l.Payloads {
			if _, err := tx.Exec(
				`INSERT INTO core_loader_payloads (loader_key, payload_code) VALUES (?,?)`,
				l.LoaderKey, p.PayloadCode,
			); err != nil {
				return fmt.Errorf("insert payload %s: %w", p.PayloadCode, err)
			}
		}
	}
	return tx.Commit()
}

// ListCoreLoaders returns every cached loader assembled with positions+payloads.
func (db *DB) ListCoreLoaders() ([]CoreLoader, error) {
	rows, err := db.Query(`SELECT loader_key, role, name, layout, replenishment, outbound_dest, inbound_source, funnel_windows, leaves_bare, takes_bare, auto_push, pulled_directly, board_hides_idle, board_shows_all_parts, no_clear_partials, hold_loaded, dwell_minutes, edge_station_uid, edge_display_name FROM core_loaders ORDER BY loader_key`)
	if err != nil {
		return nil, fmt.Errorf("list core_loaders: %w", err)
	}
	out, err := scanCoreLoaders(rows)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if err := db.attachCoreLoaderChildren(&out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// GetCoreLoader returns the cached loader with loaderKey, or nil.
func (db *DB) GetCoreLoader(loaderKey string) (*CoreLoader, error) {
	rows, err := db.Query(`SELECT loader_key, role, name, layout, replenishment, outbound_dest, inbound_source, funnel_windows, leaves_bare, takes_bare, auto_push, pulled_directly, board_hides_idle, board_shows_all_parts, no_clear_partials, hold_loaded, dwell_minutes, edge_station_uid, edge_display_name FROM core_loaders WHERE loader_key=?`, loaderKey)
	if err != nil {
		return nil, fmt.Errorf("get core_loader %s: %w", loaderKey, err)
	}
	out, err := scanCoreLoaders(rows)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	if err := db.attachCoreLoaderChildren(&out[0]); err != nil {
		return nil, err
	}
	return &out[0], nil
}

func scanCoreLoaders(rows *sql.Rows) ([]CoreLoader, error) {
	defer rows.Close()
	var out []CoreLoader
	for rows.Next() {
		var l CoreLoader
		if err := rows.Scan(&l.LoaderKey, &l.Role, &l.Name, &l.Layout, &l.Replenishment,
			&l.OutboundDest, &l.InboundSource, &l.FunnelWindows,
			&l.LeavesBare, &l.TakesBare, &l.AutoPush, &l.PulledDirectly,
			&l.BoardHidesIdle, &l.BoardShowsAllParts, &l.NoClearPartials,
		&l.HoldLoaded, &l.DwellMinutes,
			&l.EdgeStationUID, &l.EdgeDisplayName); err != nil {
			return nil, fmt.Errorf("scan core_loader: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// attachCoreLoaderChildren loads a cached loader's positions and payloads.
//
// THE POSITION ORDER IS THE DELIVERY DECISION, not presentation. The funnel
// case delivers to "the first window" and spreading fills free windows in
// order, so the sequence this returns decides which window a carrier physically
// goes to — and it has to match the order Core computes for the same loader, or
// the two sides send carriers to different places.
//
// It is sorted in Go rather than in the query because the rule is
// shared/windoworder, which both sides import: the operator's arrangement
// first, then a number-aware name sort (so W2 comes before W10). SQL can order
// by the ordinal but cannot do the number-aware half, and having the tiebreak
// in one place matters more than doing the whole thing in one statement.
//
// This read used to be `ORDER BY position_node` — plain name order, with the
// operator's arrangement discarded because there was no column to put it in.
func (db *DB) attachCoreLoaderChildren(l *CoreLoader) error {
	prows, err := db.Query(`SELECT position_node, payload_code, home_kind, ordinal FROM core_loader_positions WHERE loader_key=?`, l.LoaderKey)
	if err != nil {
		return fmt.Errorf("list positions %s: %w", l.LoaderKey, err)
	}
	for prows.Next() {
		var p CoreLoaderPosition
		if err := prows.Scan(&p.PositionNode, &p.PayloadCode, &p.HomeKind, &p.Ordinal); err != nil {
			prows.Close()
			return err
		}
		l.Positions = append(l.Positions, p)
	}
	prows.Close()
	if err := prows.Err(); err != nil {
		return err
	}
	sort.SliceStable(l.Positions, func(i, j int) bool {
		return windoworder.Less(
			windoworder.Window{Ordinal: l.Positions[i].Ordinal, Name: l.Positions[i].PositionNode},
			windoworder.Window{Ordinal: l.Positions[j].Ordinal, Name: l.Positions[j].PositionNode},
		)
	})

	yrows, err := db.Query(`SELECT payload_code FROM core_loader_payloads WHERE loader_key=? ORDER BY payload_code`, l.LoaderKey)
	if err != nil {
		return fmt.Errorf("list payloads %s: %w", l.LoaderKey, err)
	}
	defer yrows.Close()
	for yrows.Next() {
		var p CoreLoaderPayload
		if err := yrows.Scan(&p.PayloadCode); err != nil {
			return err
		}
		l.Payloads = append(l.Payloads, p)
	}
	return yrows.Err()
}

// LoaderWindowNames returns every cached loader position's node name, each
// once. The bins feed watches these alongside the claims' places, so a
// loader's windows are tracked from the moment the loader syncs - not only
// after a claim references them.
func (db *DB) LoaderWindowNames() ([]string, error) {
	rows, err := db.Query(`SELECT DISTINCT position_node FROM core_loader_positions WHERE position_node <> ''`)
	if err != nil {
		return nil, fmt.Errorf("list loader window names: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
