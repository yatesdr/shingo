package protocol

import "time"

// peer_floor_wire_test.go holds the bodies a v0.19.0 Core encodes (FloorCore),
// for each message carrying a key that release keeps for an older peer:
// testdata/peerwire/v0.19.0 holds the release's bytes (its gen.go runs inside
// the tag's tree), and the TestPeerWire_* tests (peer_wire_test.go) run them
// both ways. A key in a case's deletable list may differ, since no reader at
// the floor uses it beside the rest of that release's body (the semantic half
// is TestFloorWire_* in shingo-edge/engine and shingo-core/messaging); any
// other key stays. The v0.19.0 Edge's cases went when FloorEdge passed it
// (v0.23.0), with the keys kept for that Edge alone: EdgeRegistered's and
// EdgeHeartbeatAck's station_id, and OrderDelivered.landing_sent.

// peerFloorWireCases are the v0.19.0 Core's cases.
func peerFloorWireCases() []peerWireCase {
	const core = "the v0.19.0 Core"
	return []peerWireCase{
		{"v0.19.0/EdgeRegistered", core, []string{"station_id"},
			func() any { return &EdgeRegistered{} }, func() any { return &peerEdgeRegistered{} }, nil},
		{"v0.19.0/EdgeHeartbeatAck", core, []string{"station_id", "claims", "bin_watch"},
			func() any { return &EdgeHeartbeatAck{} }, func() any { return &floorEdgeHeartbeatAck{} },
			map[string]string{"keep_presses": `true`, "log": `{"capability":"station-log/1","era":2,"applied":0,"eras":[{"era":1,"applied":30}]}`}},
		{"v0.19.0/OrderDelivered", core, []string{"staged_expire_at", "uop_remaining", "delta_epoch", "bin_payload_code",
			"landing_sent"},
			func() any { return &OrderDelivered{} }, func() any { return &floorOrderDelivered{} }, nil},
		// The declaration's row (log_era, log_id): an Edge that predates it
		// decodes this release's type or one with a subset of its keys (the
		// v0.23.1 Edge's, the floor Edge's base), and ignores the row.
		{"v0.19.0/UOPAdjustment", core, []string{"bound", "adjusted_at"},
			func() any { return &UOPAdjustment{} }, func() any { return &floorUOPAdjustment{} },
			map[string]string{"log_era": "2", "log_id": "41"}},
	}
}

// ── The types as v0.19.0 declares them ────────────────────────────────────

type floorOwnedAnswer struct {
	Digest  string            `json:"digest"`
	Members map[string]string `json:"members,omitempty"`
}

type floorEdgeHeartbeatAck struct {
	StationID      string                      `json:"station_id"`
	ServerTS       time.Time                   `json:"server_ts"`
	Timezone       string                      `json:"timezone,omitempty"`
	DisplayName    *string                     `json:"display_name,omitempty"`
	Feeds          map[string]string           `json:"feeds"`
	Owned          map[string]floorOwnedAnswer `json:"owned"`
	Claims         map[string]string           `json:"claims"`
	BinWatch       *string                     `json:"bin_watch,omitempty"`
	Asks           []string                    `json:"asks,omitempty"`
	EphemeralTopic string                      `json:"ephemeral_topic,omitempty"`
}

type floorOrderDelivered struct {
	OrderUUID      string     `json:"order_uuid"`
	DeliveredAt    time.Time  `json:"delivered_at"`
	StagedExpireAt *time.Time `json:"staged_expire_at,omitempty"`
	BinID          *int64     `json:"bin_id,omitempty"`
	UOPRemaining   *int       `json:"uop_remaining,omitempty"`
	DeltaEpoch     int64      `json:"delta_epoch,omitempty"`
	BinPayloadCode *string    `json:"bin_payload_code,omitempty"`
	DeliveryNode   string     `json:"delivery_node,omitempty"`
	BinDestNode    string     `json:"bin_dest_node,omitempty"`
	LandingSent    bool       `json:"landing_sent,omitempty"`
}

type floorUOPAdjustment struct {
	BinID        int64     `json:"bin_id"`
	CoreNodeName string    `json:"core_node_name"`
	NewRemaining int       `json:"new_remaining"`
	Actor        string    `json:"actor"`
	AdjustedAt   time.Time `json:"adjusted_at"`
	Released     bool      `json:"released,omitempty"`
	PlacedSeq    int64     `json:"placed_seq,omitempty"`
	Bound        bool      `json:"bound,omitempty"`
	Epoch        int64     `json:"epoch,omitempty"`
	AsOfNet      *int64    `json:"as_of_net,omitempty"`
	AsOfSeq      *int64    `json:"as_of_seq,omitempty"`
	AsOfStation  string    `json:"as_of_station,omitempty"`
	PayloadCode  string    `json:"payload_code,omitempty"`
	PayloadKnown bool      `json:"payload_known,omitempty"`
}
