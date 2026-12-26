// The bodies of the asks an Edge sends Core (protocol/ask.go) and of Core's
// answers: one type per shape, both sides of the broker. Core's door bodies
// (shingo-core www.Doors) encode the answers; the Edge decodes them and
// encodes the requests.
//
// BYTE SHAPE IS THE CONTRACT. A response that stands for a map reply declares
// its fields in key order, as encoding/json writes a map, and a key the map
// always wrote carries no omitempty: a zero still writes ("as_of_station":""
// and BinCountResponse's null fences). NodeBinInfo keeps its own field order.
// PIN: TestCountMessages_Golden

package protocol

import "time"

// NodeBinInfo describes the bin state at a single core node: the row of the
// node-bins answer, whose door is gone. Nothing on the wire carries it and no
// non-test code reads it; the Edge's test fixtures still speak it, and the
// live shape is the bins feed's row (NodeBinsRow). BinID is Core's bins.id.
type NodeBinInfo struct {
	NodeName    string `json:"node_name"`
	BinID       int64  `json:"bin_id,omitempty"`
	BinLabel    string `json:"bin_label,omitempty"`
	BinTypeCode string `json:"bin_type_code,omitempty"`
	// Bare is Core's bin_types.bare for the carrier: it holds no container.
	// A CLEAR anywhere but a stage-1 window gives it its carrier back (stage
	// 2's SEND ON), whatever type the CLEAR names (Core's Doors.binClearStamp).
	Bare         bool   `json:"bare,omitempty"`
	PayloadCode  string `json:"payload_code,omitempty"`
	UOPRemaining int    `json:"uop_remaining"`
	// DeltaEpoch is Core's bins.delta_epoch, the carrier's generation: it
	// moves at each load-lifecycle boundary (BinManifestService's
	// SetForProduction and ClearForReuseTx). The live feed's field is
	// NodeBinsRow.Epoch.
	DeltaEpoch        int64   `json:"delta_epoch"`
	Manifest          *string `json:"manifest,omitempty"`
	ManifestConfirmed bool    `json:"manifest_confirmed"`
	Occupied          bool    `json:"occupied"`
	// HeldSince and HeldFor are set for a HELD carrier only: an unfinished one
	// standing in a partial home of its part, waiting to be called back. When it
	// entered the home (RFC 3339), and the line whose claim keeps it there.
	// Blank for every other carrier, and from a Core predating the fields.
	HeldSince string `json:"held_since,omitempty"`
	HeldFor   string `json:"held_for,omitempty"`
	// UOPCapacity is the carrier's part's capacity, so a board can say a
	// carrier is partial (its part set, its count above 0 and below this)
	// wherever it stands. 0 when no part is set or the part has none.
	UOPCapacity int `json:"uop_capacity,omitempty"`
	// TotesOnCart is Core's bins.totes_on_cart: the totes standing on the
	// cart, filled or empty. 0 is tops & bottoms, a real count, and is sent; nil is
	// unknown and the key is absent. TotesPerLayer is the carrier's
	// bin_types.totes_per_layer, absent for a carrier that says none. Both
	// omitempty pointers, so a plant that sets no tote numbers sends exactly
	// the bytes it did before (TestNodeBinInfo_Golden).
	TotesOnCart   *int `json:"totes_on_cart,omitempty"`
	TotesPerLayer *int `json:"totes_per_layer,omitempty"`
}

// ManifestItem describes a single line in a payload manifest TEMPLATE.
//
// PartsPerCycle is the line's ratio, an assembly consume setting: how many of
// the part one cycle of an assembly that consumes it uses, usually 1, and 1 for
// a kit; a press never reads it. A bin's count (every uop on the wire) is what
// is physically in the carrier, not this ratio. The arithmetic is count.go's
// (UOPRatio, SplitUOP, LinePieces), and docs/uop-architecture.md ("Process
// semantics") states the rule. Core and Edge ship the key's rename from
// quantity together, so no pairing reads one key and writes the other. Not the
// shape a bin-load request carries: see BinLoadItem.
type ManifestItem struct {
	PartNumber    string `json:"part_number"`
	PartsPerCycle int64  `json:"parts_per_cycle"`
	Description   string `json:"description"`
}

// BinLoadItem is a single line of a bin-load request: a part number and how
// many of it are actually in the carrier right now. A COUNT, not a ratio.
type BinLoadItem struct {
	PartNumber  string `json:"part_number"`
	Quantity    int64  `json:"quantity"`
	Description string `json:"description"`
}

// PressRow is the head of the station's log as a press was made, read under its
// count lock: the strokes up to that row were on the load the press ends or
// replaces, and Core counts none of them after it, whichever comes first.
// Absent from an older station, whose press Core takes as made when it comes.
// Additive: an older Core ignores it.
type PressRow struct {
	LogEra int64 `json:"log_era,omitempty"`
	LogID  int64 `json:"log_id,omitempty"`
}

// BinLoadRequest is a LOAD's body (the bin.load ask).
type BinLoadRequest struct {
	NodeName string `json:"node_name"`
	// BinID disambiguates when a node holds more than one bin; 0 means "the
	// one bin", the same shape as BinCountRequest and BinClearRequest. Absent
	// on the wire when 0, so a sender that never sets it sends the bytes it
	// always did.
	BinID int64 `json:"bin_id,omitempty"`
	// Epoch is the resident carrier's generation (bins.delta_epoch) as the
	// sender read it; 0 asserts nothing. Core refuses the LOAD when the
	// carrier's generation has moved since.
	Epoch int64 `json:"epoch,omitempty"`
	// Expect is what the sender read the carrier to be, in the door's own
	// terms: LoadExpectBare, LoadExpectPartial or LoadExpectReplace; ""
	// asserts nothing. There is no "empty": a node with no carrier has nothing
	// to load. Core refuses the LOAD when the carrier is not what the sender
	// read.
	Expect      string `json:"expect,omitempty"`
	PayloadCode string `json:"payload_code"`
	// UOPCount is absent-or-value: nil means nobody declared one and Core
	// answers from the payload's standard pack (it refuses instead in a partial
	// home of the part, and for a part with no standard pack: a count is
	// required there); a value is the count somebody counted, 1 or more: Core
	// refuses a LOAD of 0 (to mark a carrier empty, CLEAR it).
	UOPCount *int64        `json:"uop_count,omitempty"`
	Manifest []BinLoadItem `json:"manifest"`
	// CoreSends says the station leaves the bin's trip out of the window to
	// Core, which writes it in the LOAD's own commit, by its own setup
	// (LoaderWindow.TripOut), and answers with it (SentOrder) or with why there
	// is none (NoTrip). A tap that does not say it, an older station's, files
	// its own move: Core ends none and writes none.
	CoreSends bool `json:"core_sends,omitempty"`
	PressRow
}

// The values of BinLoadRequest.Expect.
const (
	// LoadExpectBare: the carrier holds no part (no payload code), the
	// carrier a LOAD normally fills; a bare cart is one of them.
	LoadExpectBare = "bare"
	// LoadExpectPartial: the carrier holds the part being loaded, more than
	// none and fewer than its capacity.
	LoadExpectPartial = "partial"
	// LoadExpectReplace: the carrier holds the part being loaded, more than
	// none, and the person took that tote off and set a new one on. Core
	// clears the carrier (the old count leaves the spot, booked as a CLEAR
	// books it) and loads the new count with a fresh FIFO date, in one
	// transaction. Needs Epoch.
	LoadExpectReplace = "replace"
)

// BinLoadResponse is Core's response after loading a bin.
type BinLoadResponse struct {
	// Fields in key order (the file header's byte shape).
	BinID      int64  `json:"bin_id"`
	BinLabel   string `json:"bin_label"`
	DeltaEpoch int64  `json:"delta_epoch"`
	Detail     string `json:"detail,omitempty"`
	Error      string `json:"error,omitempty"`
	// NoTrip is why the bin has no trip out, on an accept that names none in
	// SentOrder. An accept of a tap that said CoreSends with neither is an
	// older Core's.
	NoTrip      NoTrip `json:"no_trip,omitempty"`
	PayloadCode string `json:"payload_code"`
	// Rows is set on a refusal: Core's current bins rows for the node the LOAD
	// named (NodeBinsRow), for the Edge to write into its bins copy before it
	// shows the sentence. Absent on an accept.
	Rows []NodeBinsRow `json:"rows,omitempty"`
	// SentOrder is the uuid of the bin's trip out of the window, which Core
	// wrote with the LOAD. Blank, and absent, where there is none.
	SentOrder    string `json:"sent_order,omitempty"`
	Status       string `json:"status"`
	UOPRemaining int    `json:"uop_remaining"`
}

// BinCountRequest declares a count an operator made at the line against the
// bin at a node.
type BinCountRequest struct {
	NodeName string `json:"node_name"`
	// BinID disambiguates when a node holds more than one bin; 0 means "the
	// one bin", and the key is absent.
	BinID int64 `json:"bin_id,omitempty"`
	// Epoch is the carrier's generation (bins.delta_epoch) the count was
	// taken in, as the sender holds it; 0 asserts nothing. A count from a
	// generation that has ended is refused with the current one
	// (BinCountResponse.EpochRefresh), never recorded.
	Epoch     int64 `json:"epoch,omitempty"`
	ActualUOP int   `json:"actual_uop"`
	// Actor has no omitempty: the key is written even for "".
	Actor string `json:"actor"`
	// LogEra and LogID are the head of the Edge's station log, read under its
	// count lock as the count was asked: the count's row, written from Core's
	// reply, follows it. Gen is the generation the seat held then (Epoch is
	// the counted carrier's). Core counts at that row (the line's count door,
	// service.BinService.RecordCountAtLogRow); it reads no Gen.
	// Additive: an older Core ignores them.
	LogEra int64 `json:"log_era,omitempty"`
	LogID  int64 `json:"log_id,omitempty"`
	Gen    int64 `json:"gen,omitempty"`
	// PressedAt is when the count was pressed, on the Edge's clock. Core
	// refuses one pressed before a person counted the bin at Core
	// (service.CountedSinceError); absent, which is every older Edge's, it
	// takes the count as the last. Additive: an older Core ignores it.
	PressedAt *time.Time `json:"pressed_at,omitempty"`
	// Again says Core may have this count: it was asked before, and a CLEAR or a
	// PUSH took its place. Core does not write one it has a second time while
	// that is the bin's latest. Additive: an older Core ignores it.
	Again bool `json:"again,omitempty"`
}

// CarriedCount is a count Core had not answered when a CLEAR or a PUSH of the
// same bin was pressed at its window, which takes its place and brings it: the
// count as it was asked. Core writes it first in that press's transaction,
// where it would have taken the count by itself, so the bin is cleared, or sent
// on, at what it held.
type CarriedCount struct {
	BinCountRequest
	// Since is what the station's own log after the count's row (LogEra, LogID)
	// had moved the bin's count by as the CLEAR or PUSH was pressed (a CLEAR's
	// PressRow): below 0 for parts used, absent at 0. The rows may reach Core
	// after the press does.
	Since int `json:"since,omitempty"`
}

// BinCountResponse is Core's reply to a count declared from the line.
type BinCountResponse struct {
	// Fields in key order (the file header's byte shape).
	AsOfNet     *int64 `json:"as_of_net"`
	AsOfSeq     *int64 `json:"as_of_seq"`
	AsOfStation string `json:"as_of_station"`
	BinID       int64  `json:"bin_id"`
	BinLabel    string `json:"bin_label"`
	DeltaEpoch  int64  `json:"delta_epoch"`
	Detail      string `json:"detail,omitempty"`
	Discrepancy bool   `json:"discrepancy"`
	// EpochRefresh is set on the refusal of a count whose Epoch has ended:
	// the carrier and its current generation, the body a
	// SubjectBinEpochRefresh message carries. The sender adopts the stamp and
	// sends the count again under it. Absent on every other answer.
	EpochRefresh *BinEpochRefresh `json:"epoch_refresh,omitempty"`
	Error        string           `json:"error,omitempty"`
	Expected     int              `json:"expected"`
	// Rows is set on a refusal, as BinLoadResponse.Rows.
	Rows         []NodeBinsRow `json:"rows,omitempty"`
	Status       string        `json:"status"`
	UOPRemaining int           `json:"uop_remaining"`
	Warning      string        `json:"warning"`
}

// BinClearRequest clears the manifest on the bin at a node, optionally
// re-stamping the carrier's type in the same transaction.
type BinClearRequest struct {
	NodeName string `json:"node_name"`
	// BinID disambiguates when a node holds more than one bin; 0 means "the
	// one bin", and the key is absent.
	BinID int64 `json:"bin_id,omitempty"`
	// Epoch is the bin's generation as the tile read it, as
	// BinLoadRequest.Epoch: Core refuses a CLEAR of a load that has ended. 0
	// asserts nothing, which is every older station's CLEAR.
	Epoch int64 `json:"epoch,omitempty"`
	// BinTypeCode re-stamps the carrier's bin_type_id atomically with the
	// clear (dunnage floating); absent when empty.
	BinTypeCode string `json:"bin_type_code,omitempty"`
	// Unload is the person's second tap on a carrier Core holds as an
	// unfinished partial waiting in its home: clear it anyway (the clear is
	// booked as ever). Without it Core refuses to clear a held partial.
	Unload bool `json:"unload,omitempty"`
	// Layers is the height a person declares with the CLEAR, in layers of
	// totes. Core writes layers × the cart's own totes per layer to the
	// cart's count of totes, after the clear and any stamp, in the clear's
	// transaction; a carrier type that says no totes per layer gets no write.
	// 0 declares tops & bottoms. nil declares nothing and the key is absent
	// (TestBinClearRequest_Golden).
	Layers *int `json:"layers,omitempty"`
	// CoreSends leaves the empty's trip out to Core, as BinLoadRequest.CoreSends.
	CoreSends bool `json:"core_sends,omitempty"`
	PressRow
	// Count is the count this CLEAR took the place of; absent for none.
	// Additive: an older Core ignores it and clears the bin at its own number.
	Count *CarriedCount `json:"count,omitempty"`
}

// BinClearResponse is Core's reply to a bin clear. DeltaEpoch is the
// carrier's new generation stamp: the clear starts a new life, and a station
// that keeps the old stamp has every count it reports discarded. BinID is the
// carrier Core cleared, resolved from its own view of the node; the Edge adopts
// the stamp for the carrier it holds there and ignores it for any other.
// PIN: TestClearBin_TakesTheEpochCoreReturns
// PIN: TestClearBin_IgnoresTheEpochWhenADifferentCarrierIsBound
type BinClearResponse struct {
	// Fields in key order (the file header's byte shape).
	BinID    int64  `json:"bin_id"`
	BinLabel string `json:"bin_label"`
	// ClearedBinTypeCode is the carrier's cart type as an operator knows it —
	// the carrier, never a marker. Core reads it post-commit for the board's
	// CLEAR line; ClearBin logs it and nothing decides on it. Blank from a
	// Core that predates the field or could not read it.
	ClearedBinTypeCode string `json:"cleared_bin_type_code"`
	ClearedPayloadCode string `json:"cleared_payload_code"`
	// ClearedUOP is the count the carrier held, which the clear zeroed: the
	// number the Edge logs, Core's and not a cache's. 0 from a Core that
	// predates the field.
	ClearedUOP int    `json:"cleared_uop"`
	DeltaEpoch int64  `json:"delta_epoch"`
	Detail     string `json:"detail,omitempty"`
	Error      string `json:"error,omitempty"`
	// NoTrip is why the bin has no trip out, as BinLoadResponse.NoTrip.
	NoTrip NoTrip `json:"no_trip,omitempty"`
	// Rows is set on a refusal, as BinLoadResponse.Rows.
	Rows []NodeBinsRow `json:"rows,omitempty"`
	// SentOrder is the uuid of the bin's trip out, as BinLoadResponse.SentOrder.
	SentOrder string `json:"sent_order,omitempty"`
	Status    string `json:"status"`
}

// QualityHoldRequest sets or takes off a bin's hold marker with no move (the
// bin.quality_hold ask). A station takes one off (UNHOLD) and names what the
// person saw held; only an older Edge sets one here.
type QualityHoldRequest struct {
	BinID int64  `json:"bin_id"`
	By    string `json:"by"`
	Hold  bool   `json:"hold"`
	// Epoch and HoldAt are the held bin as its row showed it (HeldBinRow): the
	// load it held and when the hold was put on. Core takes the hold off only
	// while it is that one on that load. Absent from an older Edge, which acts on
	// the bin as it stands.
	Epoch  int64      `json:"epoch,omitempty"`
	HoldAt *time.Time `json:"hold_at,omitempty"`
}

// ClearHomeRequest asks Core to clear a dedicated loader's home: declare the
// carrier standing on it empty and bring a buffer partial of the home's part
// to it. Core decides how (ClearHomeResponse.Arm) and authors the orders; the
// Edge sends this one request and nothing else.
type ClearHomeRequest struct {
	// HomeNode is the home's Core node name.
	HomeNode string `json:"home_node"`
	// PartialNode names the buffer spot whose partial comes home. Blank takes
	// the first buffer spot, in the loader's order, holding a partial of the
	// home's part — the spot the station's board names.
	PartialNode string `json:"partial_node,omitempty"`
	// BinID and Epoch are the bin the person took the full off, and its load, as
	// the home's tile showed it: Core refuses the clear when another stands there
	// or it has been loaded since. Absent from an older Edge, whose clear is of
	// whatever stands there.
	BinID int64 `json:"bin_id,omitempty"`
	Epoch int64 `json:"epoch,omitempty"`
	PressRow
}

// ClearHomeResponse is Core's answer to a home clear. Status "ok" carries the
// arm Core chose, and a refusal (the one-live-clear fence, or a request naming
// no clearable home, or a trade that cannot be born) carries the sentence in
// Error. BinID and DeltaEpoch name the home's carrier and its new generation
// stamp whenever Core zeroed it — the Edge's carrierClearedInPlace takes them,
// on a refusal too — and are 0 when nothing was zeroed.
type ClearHomeResponse struct {
	// Fields in key order (the file header's byte shape).
	Arm        string `json:"arm,omitempty"`
	BinID      int64  `json:"bin_id,omitempty"`
	DeltaEpoch int64  `json:"delta_epoch,omitempty"`
	Error      string `json:"error,omitempty"`
	ParentUUID string `json:"parent_uuid,omitempty"`
	// Rows is set on a refusal: Core's current bins rows for the home (and
	// the named spot), as BinLoadResponse.Rows. Absent on an accept.
	Rows   []NodeBinsRow `json:"rows,omitempty"`
	Status string        `json:"status"`
}

// The arms a home clear takes (ClearHomeResponse.Arm).
const (
	// ClearArmDemand: a queued empty pull took the home's carrier; the partial
	// comes home when that pull lifts it.
	ClearArmDemand = "demand"
	// ClearArmSpot: Core moves the home's carrier to an open buffer spot, then
	// brings the partial home.
	ClearArmSpot = "spot"
	// ClearArmTrade: no pull and no open spot. Two robots each lift one bin and
	// set it where the other lifted: the empty goes to the partial's spot and
	// the partial comes home.
	ClearArmTrade = "trade"
)

// PreflightRequest is the payload list the Edge's preflight read-ask
// (AskPreflight) sends for the flow composer's draft. A changeover start does
// not ask; it reads the sourcing feed.
type PreflightRequest struct {
	Payloads []string `json:"payloads"`
}

// PreflightResponse is the preflight answer: Missing, the payloads with no bin
// free right now, and Absent, the subset with no bin at all (Core's
// service.PreflightResult). The composer's confirm sheet says the two apart.
type PreflightResponse struct {
	Missing []string `json:"missing"`
	Absent  []string `json:"absent"`
}

// ReleasePointsRequest asks Core, for one act, what releasing each order would
// let its robot do next (the release points read-ask, AskReleasePoints).
type ReleasePointsRequest struct {
	OrderUUIDs []string `json:"order_uuids"`
}

// ReleasePointsResponse answers ReleasePointsRequest, one point per order, in
// the request's order.
type ReleasePointsResponse struct {
	Points []ReleasePoint `json:"points"`
}

// ReleasePoint is the dynamic half of a release point: what Core's live order
// state says releasing one order lets its robot do next.
type ReleasePoint struct {
	OrderUUID string `json:"order_uuid"`
	// Found is false when Core holds no such order for the station.
	Found bool `json:"found"`
	// Enters is every node the pending segment picks up at or drops at, in
	// order, with Core's redirects applied.
	Enters []string `json:"enters"`
	// AwaitsLift is each drop node another leg must lift a bin from first.
	AwaitsLift []LiftDependency `json:"awaits_lift"`
}

// LiftDependency is one wait on a sibling's lift: the order's next segment
// sets a bin down on Node, which holds a bin now, and the lifter (its Core
// sibling) lifts from Node before any drop of its own there (Core's
// Dispatcher.ReleasePoints). CoRelease is true when both may go in one act:
// the lifter is staged at the wait whose next segment contains that lift, and
// this order picks something up before it places on Node.
type LiftDependency struct {
	LifterUUID string `json:"lifter_uuid"`
	Node       string `json:"node"`
	CoRelease  bool   `json:"co_release"`
}

// HeldPartial is one held partial of a part: an unfinished carrier waiting in
// a partial home of its part to be called back and finished. A finish-later
// claim's REQUEST lists them, oldest held first, for the operator to choose
// which one the swap fetches.
type HeldPartial struct {
	BinID        int64  `json:"bin_id"`
	BinLabel     string `json:"bin_label"`
	NodeName     string `json:"node_name"`
	UOPRemaining int    `json:"uop_remaining"`
	// HeldSince is when it entered its home, RFC 3339.
	HeldSince string `json:"held_since"`
}

// PartCreateRequest is the part.create ask's body (AskPartCreate): a part Core
// does not have, submitted at a station's changeover picker. ProcessID is the
// asking Edge's own process id, which Core records and echoes in the answer so
// the Edge applies it with no memory of the ask. BinTypeCode names one of
// Core's carrier types by code; Core resolves it. CATID, ToteLayers and
// UOPPerTote are optional: blank and nil are not given.
type PartCreateRequest struct {
	ProcessID    int64  `json:"process_id"`
	PartNumber   string `json:"part_number"`
	StandardPack int    `json:"standard_pack"`
	BinTypeCode  string `json:"bin_type_code"`
	CATID        string `json:"catid,omitempty"`
	ToteLayers   *int   `json:"tote_layers,omitempty"`
	UOPPerTote   *int   `json:"uop_per_tote,omitempty"`
}

// PartCreateResponse is what applying a yes needs: the asking process, the
// part's catalog row as the catalog feed builds it, and its carrier rows as the
// node list carries them. Repeat is true when this station and process had
// already made the part with the same fields, and nothing was written.
type PartCreateResponse struct {
	ProcessID int64                `json:"process_id"`
	Payload   CatalogPayloadInfo   `json:"payload"`
	BinTypes  []PayloadBinTypeInfo `json:"bin_types"`
	Repeat    bool                 `json:"repeat,omitempty"`
}

// BinPushRequest is the bin.push ask: send the bin on its way. Its window's
// hold comes off, and where NodeName names the window Core gives a bin that has
// no trip out of it one. A trip it has is kept as it is. A request that names no
// window, an older station's, takes the hold off and nothing more.
type BinPushRequest struct {
	BinID    int64  `json:"bin_id"`
	NodeName string `json:"node_name,omitempty"`
	// Epoch is BinClearRequest.Epoch: Core refuses a PUSH of a load that has
	// ended.
	Epoch int64 `json:"epoch,omitempty"`
	// Count is the count this PUSH took the place of, as BinClearRequest.Count.
	Count *CarriedCount `json:"count,omitempty"`
}

// BinPushResponse is the push's answer: the bin's trip out, or why it has none,
// as BinLoadResponse's.
type BinPushResponse struct {
	// Fields in key order (the file header's byte shape).
	NoTrip    NoTrip `json:"no_trip,omitempty"`
	SentOrder string `json:"sent_order,omitempty"`
	Status    string `json:"status"`
}

// ChangeoverAsk is the body of a changeover's two asks, its look and its act:
// the process changing, which Core names in its log and audit; the Edge's id
// for the changeover (0 for a START's look, before its row), which Core only
// echoes; the changeover's own episode origin when the act is asked again
// once it has orders ("" before), whose orders Core leaves alone, or, with
// OnlyOrigin (a changeover's CANCEL), the only orders Core takes; and one list
// of node names, the process's changing positions and changing spots
// together. Core is told nothing else: not which spot is kept, not the styles.
// PIN: TestChangeoverOrders_EachOrderByWhatItsRobotHasDone
type ChangeoverAsk struct {
	Process    string   `json:"process"`
	Changeover int64    `json:"changeover,omitempty"`
	Origin     string   `json:"origin,omitempty"`
	OnlyOrigin bool     `json:"only_origin,omitempty"`
	Nodes      []string `json:"nodes"`
}

// ChangeoverOrders is the answer to both, echoing the ask's Changeover and
// OnlyOrigin, which the Edge does not read: it applies an act's answer by its
// orders alone, marking the ones sent home, and neither plans nor cancels on
// it. Process names the process in the Edge's log line. Then each order Core
// picked, the station's orders still the process's at one of Nodes (a step
// still to run sets a bin there or lifts one), with what Core would do with it
// (the look, which writes nothing) or did (the act). An order that has lifted
// and whose rest only takes bins out finishes, and is not in it; nor is one
// Core has already sent home.
// PIN: TestChangeoverCancel_ThroughCoresAct
type ChangeoverOrders struct {
	Process    string            `json:"process"`
	Changeover int64             `json:"changeover,omitempty"`
	OnlyOrigin bool              `json:"only_origin,omitempty"`
	Orders     []ChangeoverOrder `json:"orders"`
}

// ChangeoverOrder is one order Core picked: the Edge's UUID for it, the node
// of the ask its rest sets a bin on, its robot ("" before one is assigned),
// what Core would do or did with it (Verdict, one of the Changeover* verdicts),
// and why, in a sentence.
type ChangeoverOrder struct {
	OrderUUID string `json:"order_uuid"`
	Node      string `json:"node"`
	Robot     string `json:"robot,omitempty"`
	Verdict   string `json:"verdict"`
	Why       string `json:"why,omitempty"`
}

// What Core does with an order a changeover picked, by what its robot has done.
const (
	// ChangeoverCancel: no robot yet, or its robot has lifted nothing: cancelled.
	ChangeoverCancel = "cancel"
	// ChangeoverRedirect: its robot waits at a station wait with a bin it set
	// down or carries: sent home with its bins (Core's redirect home).
	ChangeoverRedirect = "redirect"
	// ChangeoverRecover: its robot is moving with a bin, or waits at Core's own
	// wait with one: cancelled, and the recovery takes its bins home.
	ChangeoverRecover = "recover"
	// ChangeoverFaulted: its robot faulted: cancelled, and the recovery is
	// tried; it is the team lead's from there, not the process's.
	ChangeoverFaulted = "faulted"
)

// SendsHome reports whether the order's robot is sent home with a bin: every
// verdict but a plain cancel. A changeover START asks the operator to confirm
// only when one is.
func (o ChangeoverOrder) SendsHome() bool { return o.Verdict != ChangeoverCancel }
