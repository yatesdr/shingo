package service

import (
	"shingo/protocol/lockcheck"
	"shingocore/internal/lockorder"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
)

// Station display names. A station-keyed row should hold station_uid, never a
// name, and a screen resolves the label here on each render: a rename
// (NodeService.RenameEdge) writes edge_registry.display_name and no
// station-keyed column, and every screen, an old order's included, shows it
// next. A display_name copied onto a data table would be a second authority.
// PIN: TestStationRename_WritesNoStationKeyedColumn
//
// The lookup is on the whole string and never parses a uid.
// PIN: TestStationName_IsUidFormatAgnostic
// mission_events.rds_station holds fleet-station names and is not resolved
// here: a robot station equal to a uid would show a plant's label.

// stationNameCache is the uid→display_name map a render reads, so a list does
// not query the registry once per row. loaded is false until a read succeeds.
// It is dropped whole on a write (invalidateStationNames) and has no TTL,
// refresh or eviction: the registry holds one row per enrolled Edge.
type stationNameCache struct {
	mu     lockcheck.RWMutex[lockorder.StationNames]
	byUID  map[string]string
	loaded bool
}

// invalidateStationNames drops the cache so the next resolve re-reads. EnrollEdge,
// RenameEdge, ClaimEdge and RemoveEdge call it. It does not reload: the next
// render pays, so a failed reload shows raw ids rather than failing the write.
// PIN: TestStationName_RenameIsVisibleWithoutRestart
func (s *NodeService) invalidateStationNames() {
	s.names.mu.Lock()
	s.names.byUID = nil
	s.names.loaded = false
	s.names.mu.Unlock()
}

// stationNameMap returns the cached uid→label map, loading it if needed. A
// database error returns nil and is not cached, so a transient failure shows
// raw ids until the next render, not until the next rename or a restart.
func (s *NodeService) stationNameMap() map[string]string {
	s.names.mu.RLock()
	if s.names.loaded {
		m := s.names.byUID
		s.names.mu.RUnlock()
		return m
	}
	s.names.mu.RUnlock()

	edges, err := s.db.ListEdges()
	if err != nil {
		return nil
	}

	m := make(map[string]string, len(edges))
	for _, e := range edges {
		// An empty display_name is not a label; it would resolve to "".
		if e.StationUID == "" || e.DisplayName == "" {
			continue
		}
		m[e.StationUID] = e.DisplayName
	}

	s.names.mu.Lock()
	s.names.byUID = m
	s.names.loaded = true
	s.names.mu.Unlock()
	return m
}

// CoreSourceLabels are the labels for Core's own order sources, which have no
// registry row: a manual order from Core's orders page, the direct-dispatch and
// test-order pages. A return order Core mints for a bin an ended order left has
// no station at all: RequesterName says CoreRecoveryLabel for it.
var CoreSourceLabels = map[string]string{
	"core-operator": "Core · Manual",
	"core-direct":   "Core · Direct",
	"core-test":     "Core · Test",
}

// CoreRecoveryLabel is the label for an order Core minted to return a bin an
// ended order left (orders.recovers_order_id).
const CoreRecoveryLabel = "Core · Recovery"

// RequesterName is who asked for an order, in the words every page shows: the
// recovery's label when the order brings back an ended order's bin (recovers
// names that order), else stationName's word for its requester; "" when nobody
// is named. stationName is NodeService.StationName, or a page's stand-in for it.
// PIN: TestPinActorReaders_OrdersBoardStationLabel
func RequesterName(recovers *int64, requester string, stationName func(string) string) string {
	if recovers != nil {
		return CoreRecoveryLabel
	}
	return stationName(requester)
}

// StationName resolves one station identity to the operator's label: an
// enrolled station's display name, then CoreSourceLabels, then the identity
// itself ('*', an Edge not yet enrolled). There is no "unknown" sentinel, so a
// caller renders the result as it is.
// PIN: TestStationName_UnknownStationsFallBackToThemselves
func (s *NodeService) StationName(station string) string {
	if station == "" {
		return ""
	}
	if name := s.stationNameMap()[station]; name != "" {
		return name
	}
	if name := CoreSourceLabels[station]; name != "" {
		return name
	}
	return station
}
