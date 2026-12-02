package store

// Loader → protocol projection for the downward config sync. It lives in the
// outer store/ package because it crosses two aggregates: loaders (config) and
// nodes (position_node_id → name, since the Edge keys on node names). Core
// authors loaders and the node-list builder carries BuildLoaderInfos' output
// down to the Edge.

import (
	"fmt"
	"log"
	"strconv"
	"strings"

	"shingo/protocol"
	"shingocore/store/demands"
	"shingocore/store/internal/helpers"
	"shingocore/store/loaders"
	"shingocore/store/plantclaims"
)

// DemandRegistryStations returns the distinct station_ids present in
// demand_registry — the stations the loader-config re-derive must refresh after
// an aggregate edit.
func (db *DB) DemandRegistryStations() ([]string, error) {
	rows, err := db.DB.Query(`SELECT DISTINCT station_uid FROM demand_registry ORDER BY station_uid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// BuildLoaderInfos assembles every Core-owned loader into the protocol shape
// carried on NodeListResponse.Loaders. Each home's position node id (a window
// or a dedicated position) is resolved to its name; a home whose node has
// vanished is skipped rather than failing the whole node list.
func (db *DB) BuildLoaderInfos() ([]protocol.LoaderInfo, error) {
	ls, err := db.ListLoaders()
	if err != nil {
		return nil, err
	}
	out := make([]protocol.LoaderInfo, 0, len(ls))
	// A stage 2 is the loader a stage 1 names; the list read above holds every
	// stage 1, so this costs no statement.
	secondStage := map[int64]bool{}
	for _, l := range ls {
		if l.SecondStageLoaderID != nil {
			secondStage[*l.SecondStageLoaderID] = true
		}
	}
	for _, l := range ls {
		info := protocol.LoaderInfo{
			Name:          l.Name,
			LoaderKey:     loaders.Key(l.ID),
			Role:          l.Role,
			Layout:        l.Layout,
			Replenishment: l.Replenishment,
			OutboundDest:  l.OutboundDest,
			InboundSource: l.InboundSource,
			FunnelWindows: l.FunnelWindows,
			// A stage 1 is the loader that names a second stage. Its CLEAR
			// leaves the cart bare, and Core derives the marker from the cart's
			// own type, so the Edge needs the fact and never the code.
			LeavesBare: l.SecondStageLoaderID != nil,
			// Its mirror: stage 2 takes the bare carts and puts a bin back on.
			// The Edge draws its windows as an unloader's from this, whatever
			// the role says.
			TakesBare: secondStage[l.ID],
			AutoPush:  l.AutoPush,
			// Stage 2's finished carts stay on its windows for the process.
			PulledDirectly: l.PulledDirectly,
			// The stage-2 hold: the toggle and its dwell, the loader's own
			// settings. The Edge's tile says holding and offers the push from
			// these.
			HoldLoaded:    l.HoldLoaded,
			DwellMinutes:  l.DwellMinutes,
			// How the station's board draws; display only.
			BoardHidesIdle:     l.BoardHidesIdle,
			BoardShowsAllParts: l.BoardShowsAllParts,
			// The board's Clear partials, and the home clear Core answers.
			NoClearPartials: l.NoClearPartials,
			// The Edge that works the loader. Its display name is filled by
			// the node-list build (messaging.buildNodeList), from one registry
			// read for every loader rather than one here per loader.
			EdgeStationUID: l.StationUID,
		}

		homes, err := db.ListLoaderHomes(l.ID)
		if err != nil {
			return nil, err
		}
		// Every member's name in one query: the projection is rebuilt on every
		// node-list request and each feed memo expiry. A home on a deleted node
		// is absent from the map and skipped. A read failure fails the whole
		// projection, so HandleNodeListRequest sends no list and the Edge keeps
		// its last good cache rather than caching a loader one position short.
		names, err := db.LoaderMemberNodeNames(l.ID)
		if err != nil {
			return nil, err
		}
		for _, h := range homes {
			name, ok := names[h.PositionNodeID]
			if !ok {
				continue // position node vanished — skip rather than fail the sync
			}
			// home_kind, carried rather than left to be guessed at. Core reads
			// it in InSourcePool to keep an unassigned home out of the source
			// pool; the Edge had no way to ask, so it classified by empty
			// payload and disagreed on exactly that case.
			homeKind := h.Kind
			if homeKind == "" {
				homeKind = protocol.LoaderHomeKindHome // the column's own default
			}
			info.Positions = append(info.Positions, protocol.LoaderPosition{
				CoreNodeName: name,
				PayloadCode:  h.PayloadCode,
				HomeKind:     homeKind,
				// The operator's arrangement, carried down to the Edge.
				Ordinal: h.SortOrder,
			})
		}

		payloads, err := db.ListLoaderPayloads(l.ID)
		if err != nil {
			return nil, err
		}
		for _, p := range payloads {
			info.Payloads = append(info.Payloads, protocol.LoaderPayloadInfo{
				PayloadCode: p.PayloadCode,
			})
		}

		out = append(out, info)
	}
	return out, nil
}

// DemandDeriveSkips counts the aggregate rows one derivation passed over, by
// reason. NodeGone and WindowUnresolved are inputs the derivation could not
// resolve; the rest are config that genuinely carries no demand.
type DemandDeriveSkips struct {
	Buffer           int // BUFFER home: fed by parked returns, drives no threshold demand
	NoPayload        int // dedicated home with no payload assigned yet
	NodeGone         int // payload-bearing home whose position node no longer exists
	NoWindows        int // loader with payloads and no windows at all (not yet configured)
	WindowUnresolved int // loader with payloads and windows, none of which resolves to a node
}

// Unresolved is how many inputs the derivation could not resolve.
func (s DemandDeriveSkips) Unresolved() int { return s.NodeGone + s.WindowUnresolved }

// String lists the skips that fired, as name=count, in a fixed order.
func (s DemandDeriveSkips) String() string {
	var parts []string
	for _, f := range []struct {
		name string
		n    int
	}{
		{"buffer", s.Buffer}, {"no_payload", s.NoPayload}, {"node_gone", s.NodeGone},
		{"no_windows", s.NoWindows}, {"window_unresolved", s.WindowUnresolved},
	} {
		if f.n > 0 {
			parts = append(parts, f.name+"="+strconv.Itoa(f.n))
		}
	}
	return "skips{" + strings.Join(parts, " ") + "}"
}

// DemandDeriveReport is one station's derive: what went in, what came out, and
// what the sync did with it.
type DemandDeriveReport struct {
	Station           string
	LoadersIn         int // active loaders read (ListLoaders is plant-wide)
	RowsOut           int // entries derived
	RowsWithThreshold int // entries with replenish_uop_threshold > 0
	PriorRows         int // rows the station held before the sync
	Changes           int // threshold changes the sync reported
	Skips             DemandDeriveSkips
	Refused           bool
}

// String is the derive line's body.
func (r DemandDeriveReport) String() string {
	outcome := "committed"
	if r.Refused {
		outcome = "refused"
	}
	return fmt.Sprintf("station=%s outcome=%s loaders=%d rows=%d thresholded=%d prior=%d changes=%d %s",
		r.Station, outcome, r.LoadersIn, r.RowsOut, r.RowsWithThreshold, r.PriorRows, r.Changes, r.Skips)
}

// DeriveDemandRegistry re-derives stationID's demand_registry from the loader
// aggregate and syncs it, printing exactly one line for the station whatever
// the outcome. It is the single writer path for both triggers, a loader config
// edit (LoaderService.rederive) and an edge (re)connect (HandleEdgeRegister);
// nothing on a timer calls it. A derivation with no rows that skipped an input it could not resolve is
// refused by the sync (demands.SyncDerivedRegistry): the station's rows are
// kept and no change is returned. An empty derivation with nothing unresolved
// commits. The returned changes are exactly SyncRegistry's; an error returns
// none. PIN: TestDeriveDemandRegistry_RefusesOnlyTheUnresolvedEmpty
func (db *DB) DeriveDemandRegistry(stationID string) (DemandDeriveReport, []demands.RegistryChange, error) {
	entries, rep, err := db.buildDemandRegistry(stationID)
	if err != nil {
		log.Printf("demand registry derive: station=%s outcome=error stage=build: %v", stationID, err)
		return rep, nil, err
	}
	out, err := demands.SyncDerivedRegistry(db.DB, stationID, entries, rep.Skips.Unresolved() > 0)
	if err != nil {
		log.Printf("demand registry derive: station=%s outcome=error stage=sync %s: %v", stationID, rep.Skips, err)
		return rep, nil, err
	}
	rep.PriorRows, rep.Changes, rep.Refused = out.PriorRows, len(out.Changes), out.Refused
	log.Printf("demand registry derive: %s", rep)
	return rep, out.Changes, nil
}

// BuildDemandRegistryFromAggregate derives the manual_swap demand_registry
// entries for stationID from the Core-owned bin_loaders aggregate. The
// threshold monitor consumes the ReplenishUOPThreshold values. CoreNodeName is the position node
// (dedicated_positions) or the loader's first window node (shared_window) — a real
// node, since the loader has no node identity of its own; the threshold monitor keys
// a place by it and the part. The runtime writers go through
// DeriveDemandRegistry, which adds the skip counts and the refusal; this bare
// form is for seeddev, which syncs the result itself.
func (db *DB) BuildDemandRegistryFromAggregate(stationID string) ([]demands.RegistryEntry, error) {
	entries, _, err := db.buildDemandRegistry(stationID)
	return entries, err
}

// buildDemandRegistry is the derivation, with its counts. ListLoaders is
// plant-wide; each entry is kept for the station that owns its position
// (plantclaims.ClaimingStationsSQL, the reading landings use), so a loader's
// replenishment goes to the Edge that owns its node. A position no station owns
// yet is kept for every station, so no plant loses a threshold, and the
// plant.claims handler re-derives once ownership is known.
// PIN: TestDemandRegistryPin_ALoaderIsDerivedForTheStationThatOwnsItsPosition
func (db *DB) buildDemandRegistry(stationID string) ([]demands.RegistryEntry, DemandDeriveReport, error) {
	rep := DemandDeriveReport{Station: stationID}
	ls, err := db.ListLoaders()
	if err != nil {
		return nil, rep, err
	}
	rep.LoadersIn = len(ls)
	var out []demands.RegistryEntry
	for _, l := range ls {
		entries, err := db.deriveLoaderEntries(stationID, l, &rep.Skips)
		if err != nil {
			return nil, rep, err
		}
		out = append(out, entries...)
	}
	out, err = db.keepOwnedEntries(stationID, out)
	if err != nil {
		return nil, rep, err
	}
	rep.RowsOut = len(out)
	for _, e := range out {
		if e.ReplenishUOPThreshold > 0 {
			rep.RowsWithThreshold++
		}
	}
	return out, rep, nil
}

// deriveLoaderEntries derives one loader's registry entries, counting what it
// skips into skips.
func (db *DB) deriveLoaderEntries(stationID string, l loaders.Loader, skips *DemandDeriveSkips) ([]demands.RegistryEntry, error) {
	role := protocol.ClaimRole(l.Role)

	// A consume loader drains, so a threshold it carries (a row older than the
	// service's refusal, or a hand edit) is zeroed, not skipped: the entry also
	// carries the manual_swap binding.
	// PIN: TestBuildDemandRegistry_ConsumeThresholdDerivesNoThreshold
	consumeThreshold := l.Role == loaders.RoleConsume && l.Replenishment == loaders.ReplenishmentThreshold
	if consumeThreshold {
		log.Printf("demand registry: loader %q (%s) is consume+threshold, which nothing acts on — deriving its entries with no threshold; fix the loader's replenishment mode", l.Name, loaders.Key(l.ID))
	}
	thresholdFor := func(v int) int {
		if consumeThreshold {
			return 0
		}
		return v
	}

	homes, err := db.ListLoaderHomes(l.ID)
	if err != nil {
		return nil, err
	}
	// One query for every member name, as in BuildLoaderInfos.
	names, err := db.LoaderMemberNodeNames(l.ID)
	if err != nil {
		return nil, err
	}
	var out []demands.RegistryEntry
	for _, h := range homes {
		// A BUFFER slot holds kept partials, pins no payload and drives no
		// threshold demand (parked returns feed it). Skipped by kind, not by
		// blank payload, so it is not read as an unconfigured position.
		if h.Kind == loaders.HomeKindBuffer {
			skips.Buffer++
			continue
		}
		// A home with no payload drives no demand either: a shared_window
		// loader's homes are windows (bin_loader_payloads governs), and a new
		// dedicated position waits for its payload. Only the unassigned position
		// is counted; a window without a payload is its normal shape.
		if h.PayloadCode == "" {
			if l.Layout != loaders.LayoutSharedWindow {
				skips.NoPayload++
			}
			continue
		}
		name, ok := names[h.PositionNodeID]
		if !ok {
			skips.NodeGone++
			continue
		}
		out = append(out, demands.RegistryEntry{
			StationUID:            stationID,
			CoreNodeName:          name,
			LoaderID:              l.ID,
			Role:                  role,
			PayloadCode:           h.PayloadCode,
			OutboundDest:          l.OutboundDest,
			ReplenishUOPThreshold: thresholdFor(h.UOPThreshold),
		})
	}

	payloads, err := db.ListLoaderPayloads(l.ID)
	if err != nil {
		return nil, err
	}
	if len(payloads) == 0 {
		return out, nil
	}
	// A shared_window loader has no node of its own, so its pooled demand is
	// addressed at its first window node; the Edge resolves the loader by
	// LoaderKey, so any stable member serves. A window-less loader is not yet
	// configured and drives no demand; one whose windows all vanished is
	// configured and unresolved.
	addr := ""
	for _, h := range homes {
		if n, ok := names[h.PositionNodeID]; ok {
			addr = n
			break
		}
	}
	if addr == "" {
		if len(homes) == 0 {
			skips.NoWindows++
		} else {
			skips.WindowUnresolved++
		}
		return out, nil
	}
	for _, p := range payloads {
		out = append(out, demands.RegistryEntry{
			StationUID:            stationID,
			CoreNodeName:          addr,
			LoaderID:              l.ID,
			Role:                  role,
			PayloadCode:           p.PayloadCode,
			OutboundDest:          l.OutboundDest,
			ReplenishUOPThreshold: thresholdFor(p.UOPThreshold),
		})
	}
	return out, nil
}

// keepOwnedEntries drops the entries whose position another station owns. One
// read for the whole derivation: each entry node's owning stations, none for a
// node no station claims.
func (db *DB) keepOwnedEntries(stationID string, entries []demands.RegistryEntry) ([]demands.RegistryEntry, error) {
	if len(entries) == 0 {
		return entries, nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.CoreNodeName)
	}
	rows, err := db.Query(`SELECT n.name, c.station_uid FROM unnest($1::text[]) AS n(name)
		JOIN LATERAL (`+plantclaims.ClaimingStationsSQL("n.name")+`) c(station_uid) ON true`, names)
	if err != nil {
		return nil, fmt.Errorf("demand registry owners: %w", err)
	}
	defer rows.Close()
	owners := map[string]map[string]bool{}
	for rows.Next() {
		var name, station string
		if err := rows.Scan(&name, &station); err != nil {
			return nil, fmt.Errorf("demand registry owners: %w", err)
		}
		if owners[name] == nil {
			owners[name] = map[string]bool{}
		}
		owners[name][station] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("demand registry owners: %w", err)
	}
	kept := entries[:0]
	for _, e := range entries {
		if o := owners[e.CoreNodeName]; o == nil || o[stationID] {
			kept = append(kept, e)
		}
	}
	return kept, nil
}

// ConsumeWindow is one window of a loader that acts as an unloader (a consume
// loader, or a two-stage unloader's stage 2), with the loader's outbound
// group: the group's node id (0 when no node carries its name) and whether the
// group declares any level.
type ConsumeWindow struct {
	Group    string
	GroupID  int64
	Kanban   bool
	NodeID   int64
	NodeName string
}

// ConsumeWindowsAt returns every window of the active loaders acting as an
// unloader (loaders.ActsAsUnloaderSQL) that have a window at any of nodeIDs,
// by group, then loader, then the plant's
// window order (bin_loader_homes.sort_order): the groups whose fill a station
// watching those windows is shown, and every cart the group's walk reads. One
// statement; none for no ids. A loader whose carts the process pulls straight
// off its windows stores no destination and is not returned.
func (db *DB) ConsumeWindowsAt(nodeIDs []int64) ([]ConsumeWindow, error) {
	if len(nodeIDs) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(nodeIDs))
	args := make([]any, 0, len(nodeIDs))
	for i, id := range nodeIDs {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args = append(args, id)
	}
	rows, err := db.DB.Query(`SELECT l.outbound_dest, COALESCE(g.id, 0),
			`+helpers.DeclaresLevelSQL("g.id")+`,
			h.position_node_id, n.name
		FROM bin_loaders l
		JOIN bin_loader_homes h ON h.loader_id = l.id
		JOIN nodes n ON n.id = h.position_node_id
		LEFT JOIN nodes g ON g.name = l.outbound_dest
		WHERE l.archived_at IS NULL AND `+loaders.ActsAsUnloaderSQL("l")+` AND l.outbound_dest <> ''
		  AND l.id IN (SELECT loader_id FROM bin_loader_homes WHERE position_node_id IN (`+
		strings.Join(placeholders, ",")+`))
		ORDER BY l.outbound_dest, l.id, h.sort_order, h.position_node_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("consume windows: %w", err)
	}
	defer rows.Close()
	var out []ConsumeWindow
	for rows.Next() {
		var w ConsumeWindow
		if err := rows.Scan(&w.Group, &w.GroupID, &w.Kanban, &w.NodeID, &w.NodeName); err != nil {
			return nil, fmt.Errorf("scan consume window: %w", err)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}
