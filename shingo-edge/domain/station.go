package domain

import "time"

// Station is one operator station on the edge — physical area that an
// operator manages. Holds device + health state plus the area label
// and sequence used to render the HMI.
type Station struct {
	ID               int64      `json:"id"`
	ProcessID        int64      `json:"process_id"`
	Code             string     `json:"code"`
	Name             string     `json:"name"`
	Note             string     `json:"note"`
	AreaLabel        string     `json:"area_label"`
	Sequence         int        `json:"sequence"`
	ControllerNodeID string     `json:"controller_node_id"`
	Enabled          bool       `json:"enabled"`
	HealthStatus     string     `json:"health_status"`
	LastSeenAt       *time.Time `json:"last_seen_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	// CoreLoaderKey is the Core loader this screen was made or taken for
	// (operator_stations.core_loader_key, v57): "Make a screen" and the Edge's
	// own take write it. Blank on a screen a person made.
	CoreLoaderKey string `json:"core_loader_key,omitempty"`
	// DeletedAt is set on a tombstone: a screen the delete kept because
	// changeover history names it (Edge v64). Lists leave it out; a read by id
	// sees it, and a screen's own doors answer it as not found.
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
	// Joined fields
	ProcessName string `json:"process_name"`
}

// StationInput is the request shape for creating or updating a Station
// — the persisted fields minus ID, timestamps, joined columns, and
// server-managed health state.
type StationInput struct {
	ProcessID        int64  `json:"process_id"`
	Code             string `json:"code"`
	Name             string `json:"name"`
	Note             string `json:"note"`
	AreaLabel        string `json:"area_label"`
	Sequence         int    `json:"sequence"`
	ControllerNodeID string `json:"controller_node_id"`
	Enabled          bool   `json:"enabled"`
	// CoreLoaderKey is written on create only, and never from a request: a
	// screen's edit cannot set or clear which loader it was made for.
	CoreLoaderKey string `json:"-"`
}
