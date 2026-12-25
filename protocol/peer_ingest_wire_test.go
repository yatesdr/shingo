package protocol

// peer_ingest_wire_test.go holds the order.ingest and order.request bodies a
// v0.22.0 Edge encodes (testdata/peerwire/v0.22.0; its gen.go wrote the same
// bytes at v0.21.1 and v0.21.0, so one frozen copy stands for the three): the
// TestPeerWire_* tests (peer_wire_test.go) run them both ways. Today's Edge
// adds to the ingest the row of its log the count was read at (log_era,
// log_id); a Core of those releases decodes the body and books the same count,
// ignoring the two keys. The other direction, an older Edge's ingest with no
// row named, is Core's to anchor itself
// (TestApplyIngestManifest_TheCountIsAnchoredAtTheRowItNames, its "none" cases).

// peerIngestWireCases are the v0.22.0 cases. Today's Edge adds to a move the
// row of its log the Material page's count stands at (log_era, log_id), and to
// a move out of containment the end of its bin's hold (quality_release); a Core
// of those releases decodes the body and claims with the same count, ignoring
// the three keys. An older Edge's move names no row, and Core's claim takes
// today's path (TestMaterialMove_AnOlderEdgesCountIsClaimedAsToday).
func peerIngestWireCases() []peerWireCase {
	return []peerWireCase{
		{"v0.22.0/OrderIngestRequest", "the v0.22.0 Edge", nil,
			func() any { return &OrderIngestRequest{} }, func() any { return &peer22OrderIngestRequest{} },
			map[string]string{"log_era": `2`, "log_id": `41`}},
		{"v0.22.0/OrderRequest", "the v0.22.0 Edge", nil,
			func() any { return &OrderRequest{} }, func() any { return &peer22OrderRequest{} },
			map[string]string{"log_era": `2`, "log_id": `57`, "quality_release": `true`}},
	}
}

// ── The types as v0.22.0 declares them (and v0.21.1, v0.21.0) ─────────────

type peer22IngestManifestItem struct {
	PartNumber  string `json:"part_number"`
	Quantity    int64  `json:"quantity"`
	Description string `json:"description,omitempty"`
}

type peer22OrderIngestRequest struct {
	OrderUUID   string                     `json:"order_uuid"`
	PayloadCode string                     `json:"payload_code"`
	BinLabel    string                     `json:"bin_label"`
	BinID       int64                      `json:"bin_id,omitempty"`
	BinEpoch    int64                      `json:"bin_epoch,omitempty"`
	SourceNode  string                     `json:"source_node"`
	Quantity    int64                      `json:"quantity"`
	Manifest    []peer22IngestManifestItem `json:"manifest,omitempty"`
	ProducedAt  string                     `json:"produced_at,omitempty"`
	DeclaredQty int64                      `json:"declared_qty,omitempty"`
	CalledBy    string                     `json:"called_by,omitempty"`
	OrderID     string                     `json:"order_id,omitempty"`
}

type peer22OrderRequest struct {
	OrderUUID       string `json:"order_uuid"`
	OrderType       string `json:"order_type"`
	PayloadCode     string `json:"payload_code,omitempty"`
	PayloadDesc     string `json:"payload_desc,omitempty"`
	Quantity        int64  `json:"quantity"`
	DeliveryNode    string `json:"delivery_node,omitempty"`
	SourceNode      string `json:"source_node,omitempty"`
	Priority        int    `json:"priority,omitempty"`
	ProcessNode     string `json:"process_node,omitempty"`
	RetrieveEmpty   bool   `json:"retrieve_empty,omitempty"`
	Want            string `json:"want,omitempty"`
	RemainingUOP    *int   `json:"remaining_uop,omitempty"`
	SkipAutoConfirm bool   `json:"skip_auto_confirm,omitempty"`
	OriginID        string `json:"origin_id,omitempty"`
	OriginClass     string `json:"origin_class,omitempty"`
	BinID           int64  `json:"bin_id,omitempty"`
	QualityHoldBy   string `json:"quality_hold_by,omitempty"`
}
