package protocol

import (
	"encoding/json"
	"time"
)

// Data is the payload for TypeData messages.
// Subject selects the sub-schema; Body carries the subject-specific data.
type Data struct {
	// Subject selects the body's schema: a Subject constant, dotted
	// ("edge.heartbeat").
	Subject string `json:"subject"`
	// Body is the subject's payload. It stays raw JSON until the handler
	// registered for Subject decodes it, so an unhandled subject never has its
	// body read.
	Body json.RawMessage `json:"data"`
}

// --- Edge lifecycle data schemas ---

// CellProcessBinding is one reporting point inside a cell-catalog entry: the
// (process, style, PLC tag) tuple an edge scores.
type CellProcessBinding struct {
	ProcessID int64  `json:"process_id"`
	StyleID   int64  `json:"style_id"`
	PLCName   string `json:"plc_name"`
	TagName   string `json:"tag_name"`
}

// CellCatalogEntry groups an edge's reporting points by PLC into a "cell" Core
// can offer in the cell picker. CellLabel is the grouping PLCName.
type CellCatalogEntry struct {
	CellLabel string               `json:"cell_label"`
	Processes []CellProcessBinding `json:"processes"`
}

// CellCatalog is SubjectEdgeCells' body: an Edge's whole cell catalog. It
// names no station; the sender is the envelope's Address.Station.
type CellCatalog struct {
	// Digest is CellCatalogDigest(Cells), set by the Edge where it builds the
	// catalog. Core should keep it with the station's cells and answer OwnedCells
	// with it on the heartbeat ack (OwnedSingleton), never recomputing it.
	Digest string `json:"digest"`
	// Cells is every cell the Edge reports. NOT omitempty: an empty catalog is a
	// value, and Core empties the station's cells on it.
	Cells []CellCatalogEntry `json:"cells"`
}

// EdgeRegister is sent by an edge on startup. The station is not in the body:
// it is the envelope's Address.Station, the uid the edge mints at first start
// and keeps in its config. Core introduces a uid it has never seen as an
// unclaimed station.
type EdgeRegister struct {
	// Hostname is the OS hostname: attribute data and a weak duplicate signal,
	// since two Pis flashed from one SD image share it.
	Hostname string `json:"hostname"`
	// Instance is a random id drawn once per process at boot. It is the only
	// field that separates two clones of one SD card (same hostname, same
	// station uid), and Core alarms when a displaced instance returns: a reboot
	// draws a value it has never used and a live process keeps its own. Absent
	// means "cannot judge", as from an older Edge; an older Core ignores it.
	Instance string `json:"instance,omitempty"`
	// Version is the edge application's software version.
	Version string `json:"version"`
	// Timezone is the edge's plant display zone (IANA name, e.g.
	// "America/Chicago"), read from its live config at send time, so Core's
	// /edges page shows each station's zone. Empty on an unconfigured edge,
	// which the table shows as "go set it". Additive: an older Core drops the
	// unknown field (the wire decoders accept unknown fields), and an older
	// edge sends nothing, which a new Core reads as "unknown".
	Timezone string `json:"timezone,omitempty"`
	// SchemaVersion is the schema_migrations version the Edge's boot
	// migration left its database at, sent on register only (it cannot change
	// while the process lives) and shown on Core's /edges page beside Core's
	// own. -1 is "could not read it" (a failed Latest at boot); 0 or absent is
	// an edge that predates the versioned runner, not a fault. Additive: an
	// older Core drops it.
	SchemaVersion int `json:"schema_version,omitempty"`
	// Catalog is the edge's cell catalog, as on CellCatalog. Additive and
	// omitempty: an older Core ignores it, and absent means no catalog, not
	// an error.
	Catalog []CellCatalogEntry `json:"catalog,omitempty"`
}

// EdgeHeartbeat is sent periodically by an edge. The station is the envelope's
// Address.Station.
type EdgeHeartbeat struct {
	// Timezone mirrors EdgeRegister.Timezone on every heartbeat, read from the
	// live config at send time: a zone saved mid-run is reported from the next
	// heartbeat, though the Edge's own display keeps its boot zone until a
	// restart.
	Timezone string `json:"timezone,omitempty"`
	// Feeds names, per Core feed this Edge holds (FeedContainment, ...), the
	// digest it holds — "" when it holds nothing yet. Core answers each key on
	// the ack and sends the feed where they differ (see feeds.go). Core
	// answers only the keys named, so null and {} alike (an Edge that predates
	// feeds) are sent no feed; not omitempty, so a new Edge sends at least {}.
	Feeds map[string]string `json:"feeds"`
	// Owned is the other direction of THE RULE (feeds.go): per family of data
	// this Edge owns and Core holds a copy of (AllOwned), the family's digest
	// as this Edge holds it, OwnedDigest of its members. Core answers each
	// family on the ack (EdgeHeartbeatAck.Owned) and the Edge sends the members
	// that differ. Absence, three ways. nil (null; not omitempty, so a new Edge
	// sends at least {}) quotes no map, and Core answers no Owned. A family
	// left off is one this Edge could not read: Core answers nothing for it
	// and nothing is sent for it. A family that holds none is present at
	// OwnedDigest of no members, a real digest, never "".
	Owned map[string]string `json:"owned"`
	// PlacedSeqHigh is the highest placement stamp a seat of this Edge was
	// told, 0 for none: of a landing, a lift or a Released applied at its
	// node (BinLanded, BinPickedUp, UOPAdjustment PlacedSeq), each a value
	// Core drew. A Core whose placement sequence is behind it (restored from a
	// backup) moves the sequence up to it and logs it, so its next placement
	// outranks every stamp an Edge holds. Absent from an Edge older than it
	// and from one told no stamp.
	// PIN: TestHeartbeat_AStampPastTheSequenceMovesItUp
	PlacedSeqHigh int64 `json:"placed_seq_high,omitempty"`
	// ClockOffsetMS is this Edge's clock minus Core's, as the Edge last measured
	// it on a heartbeat Core answered within two seconds: out by one at most.
	// This envelope's own ts cannot say it, as what the heartbeat waited on its
	// way reads as the Edge being behind. Absent from an Edge whose run has had no
	// such answer, and from an older one: Core keeps the reading it has.
	// PIN: TestOnCoreAck_ItReadsItsClockOffAPromptAnswer
	// PIN: TestHeartbeat_RecordsTheEdgesClockOffset
	ClockOffsetMS *int64 `json:"clock_offset_ms,omitempty"`
	// Log is this Edge's log as it stands (LogHead): its era, its head and
	// its start rows. Core answers it on the ack (EdgeHeartbeatAck.Log). nil
	// (absent) is an Edge on the old stream, an older Edge or one that writes
	// no log: Core answers no Log and leaves the station's applied row alone.
	// PIN: TestLogHeartbeat_AnOlderEdgeIsOnTheOldStream
	Log *LogHead `json:"log,omitempty"`
}

// EdgeRegistered acknowledges edge registration.
type EdgeRegistered struct {
	// Message is a human-readable status message.
	Message string `json:"message,omitempty"`
	// EphemeralTopic is the ephemeral topic (ephemeral.go) Core has created
	// and verified, as on EdgeHeartbeatAck.EphemeralTopic; absent when it has
	// none. Every registration and every ack states it afresh.
	EphemeralTopic string `json:"ephemeral_topic,omitempty"`
}

// EdgeHeartbeatAck acknowledges a heartbeat.
type EdgeHeartbeatAck struct {
	// ServerTS is Core's clock when it answered. The edge compares it with its
	// own and shows the offset on /status, Core's outbox delay in it, and
	// measures the one it reports by it (EdgeHeartbeat.ClockOffsetMS).
	ServerTS time.Time `json:"server_ts"`
	// Timezone is the plant's IANA zone as explicitly configured on Core, empty
	// when Core has not been told. It is not Core's resolved zone: that folds
	// in Core's own default, which would reach every edge as if chosen and
	// clear the blank-zone warnings. An edge adopts it only to fill a blank,
	// never over a zone typed locally (shingo-edge adoptPlantTimezone).
	// Additive: an older edge ignores the field, and an older Core sends
	// nothing, which a new edge reads as "Core has no opinion".
	Timezone string `json:"timezone,omitempty"`
	// DisplayName is the station's name for people, as Core's registry holds it
	// (edge_registry.display_name, set on Core's Stations page). Core owns it;
	// the Edge shows it and has no control that edits it. A pointer, because
	// absent and empty differ: nil (no key) is no answer (an older Core, or a
	// registry write for this heartbeat that failed or found no row), and the
	// Edge keeps the name it holds; "" is Core holding no name, and the Edge
	// shows the uid. Additive: an older Edge ignores the key.
	DisplayName *string `json:"display_name,omitempty"`
	// Feeds is Core's current digest for each key the heartbeat named that Core
	// could read. A key Core failed to read is absent, not "" (a digest of
	// nothing), so the Edge confirms nothing it was not told. Not omitempty: a
	// new Core sends at least {}, and nil is how the Edge recognises an older
	// Core and keeps its own timers running.
	Feeds map[string]string `json:"feeds"`
	// Owned answers the heartbeat's Owned: per family it named that Core could
	// read, Core's digest of what it holds from this Edge and, only when that
	// differs from the heartbeat's, the members (OwnedAnswer). The Edge sends
	// each member it holds that differs or that Core lacks, sends empty each
	// member Core holds that it lacks, and confirms the rest. Absence, three
	// ways, as on the heartbeat. nil (null; not omitempty) is no answer: the
	// Edge sends and settles nothing. A family left off is one Core could not
	// read (or does not serve): the Edge sends and confirms nothing for it. A
	// family whose answer holds no members is Core holding none.
	Owned map[string]OwnedAnswer `json:"owned"`
	// Asks is every ask kind this Core answers (protocol.AskKinds, as
	// registered), sorted. The Edge sends an ask of a kind only while the last
	// ack named it, and refuses the act otherwise, but for a press Core can check
	// made before the Edge's first ack since it started, which waits
	// (KeepPresses). nil (absent) is a Core without the ask pair.
	// PIN: TestAskOrRefuse_ACoreWithoutTheKindIsRefused, TestCoreAnswers_NotHeardYetWaits
	Asks []string `json:"asks,omitempty"`
	// KeepPresses says every press (AskIsPress), and every order that names the
	// load it was pressed on (OrderRequest.Epoch), is safe at this Core however
	// late it comes, so a station may keep it until Core answers: Core does not
	// act on one when what it names has changed, and answers a second copy with
	// the first answer. Absent from an older Core, which acts on a late one.
	// Additive: an older Edge ignores it.
	// PIN: TestHeartbeatAck_SaysPressesMayBeKept
	// PIN: TestWindowPressDoors_ACopyThatLandsAnHourLate
	KeepPresses bool `json:"keep_presses,omitempty"`
	// EphemeralTopic is the ephemeral topic (ephemeral.go) this Core created
	// and whose retention it read back and verified; absent when it has none.
	// An Edge touches the topic only while the last ack or registration named
	// it: absent from a later one (an older Core, or one that could not verify
	// it) stops the Edge's reader and writer. Additive: an older Edge ignores
	// the key and does not read the topic.
	// PIN: TestRobotWatch_SentOnlyWhileShownAndNamed
	EphemeralTopic string `json:"ephemeral_topic,omitempty"`
	// Log answers the heartbeat's Log (LogAnswer): the log's capability, the
	// station's era at Core and the row Core has applied in it. Absent when
	// the heartbeat named no log, or Core could not read its applied row. An
	// Edge should ship pages only while the last ack names the capability and
	// an era. Additive: an older Edge ignores the key.
	Log *LogAnswer `json:"log,omitempty"`
}

// OwnedAnswer is Core's answer for one Edge-owned family on the heartbeat ack
// (EdgeHeartbeatAck.Owned).
type OwnedAnswer struct {
	// Digest is OwnedDigest of the members Core holds for the family from this
	// Edge, each at the digest that arrived with it. Equal to the heartbeat's
	// quote: the family has converged, and Members is left off.
	Digest string `json:"digest"`
	// Members is what Core holds, member name to digest, sent only when Digest
	// differs from the quote. Absent and {} both mean Core holds none: the
	// digest compare decides whether members were sent, never their presence,
	// which is why omitempty is safe here. A member at "" is one Core holds
	// with no digest (for claims, a mirrored process with no report row):
	// never equal to the Edge's, so the Edge sends it, or sends it empty.
	Members map[string]string `json:"members,omitempty"`
}

// --- Order payloads: Edge -> Core ---

// OrderRequest is a new transport order from edge.
type OrderRequest struct {
	// OrderUUID is the order's id, a UUID v4 the edge generates; every later
	// message about the order carries it.
	OrderUUID string `json:"order_uuid"`
	// OrderType is one of retrieve, retrieve_empty, move or complex. Intake
	// refuses a type no planner serves (TermUnknownType).
	OrderType OrderType `json:"order_type"`
	// PayloadCode is the registered payload Core sources material by.
	PayloadCode string `json:"payload_code,omitempty"`
	// PayloadDesc is a human-readable description of the payload.
	PayloadDesc string `json:"payload_desc,omitempty"`
	// Quantity is the number of items or units asked for.
	Quantity int64 `json:"quantity"`
	// DeliveryNode is where to deliver; required for a retrieve and a move.
	DeliveryNode string `json:"delivery_node,omitempty"`
	// SourceNode is where to pick up. Required for a move. Optional for a
	// retrieve or retrieve_empty, where it names a supermarket group to pull
	// from; blank is Core's global FIFO search.
	SourceNode string `json:"source_node,omitempty"`
	// Priority: higher is more urgent; 0 by default.
	Priority int `json:"priority,omitempty"`
	// ProcessNode is the press the order serves: the Core node name of the
	// claim whose cell the order is for. It says for whom, not where (on an
	// index press's outside position or a supermarket pull neither SourceNode
	// nor DeliveryNode is the press). Core keys every per-press reading on it:
	// a strict kanban's admission, the futility tuple, the history row's
	// reference and the labels. The Edge sets it once, at creation; blank is
	// an order for no press (a person's move, a loader's, an older Edge's), an
	// outsider at every strict kanban. ComplexOrderRequest carries the same
	// field under the same tag and meaning.
	ProcessNode string `json:"process_node,omitempty"`
	// RetrieveEmpty asks for an empty carrier rather than a full one. An older
	// Edge's retrieve with this set is promoted to retrieve_empty at intake.
	RetrieveEmpty bool `json:"retrieve_empty,omitempty"`
	// Want is the height the empty is wanted at, stated by the asker, on an
	// empty retrieve only. None (the zero value, omitted) lets Core derive it
	// where the carrier is set down; a stated one is taken exactly: that height
	// or wait, not a partial to finish and not the plant-wide scan. SEND BACK's
	// pull states TopsAndBottomsOnly. Additive: an older Core ignores it and
	// takes any empty, so Core deploys first; an older Edge sends none.
	Want Height `json:"want,omitzero"`
	// RemainingUOP is the count a person declared for the bin a move lifts:
	// nil claims the bin as it stands, >0 sets its manifest to that count, 0
	// or less clears it (BinManifestService.ConfirmClaimTx). Core ignores it on
	// an empty retrieve; only a move sends it.
	RemainingUOP *int `json:"remaining_uop,omitempty"`
	// LogEra and LogID name the row of the Edge's station log RemainingUOP
	// stands at: the count row the Material page's release (door 3) writes in
	// the transaction that creates the move, so the count holds every stroke
	// at or below the row and none above it; zero for none (no count, an
	// older Edge). Core carries them on the order to the bin claim, which
	// applies the count at that row with no generation bump where the station
	// counts from its log there (service.BinManifestService.ConfirmClaimAtLogRowTx).
	// Additive: an older Core ignores them and claims as it does without them.
	// PIN: TestMaterialRelease_TheCountIsARowOfTheLogTheMoveNames
	// PIN: TestPeerWire_AnAddedKeyIsTodaysAndThePeersIgnoreIt
	LogEra int64 `json:"log_era,omitempty"`
	LogID  int64 `json:"log_id,omitempty"`
	// SkipAutoConfirm keeps Core's stuck-delivered sweep from confirming this
	// order on arrival: a person confirms it after loading or unloading the
	// bin. Core honours it on any order. No production Edge path sets it here:
	// the side cycles that need it ask through LoaderRetrieveRequest's own
	// SkipAutoConfirm.
	SkipAutoConfirm bool `json:"skip_auto_confirm,omitempty"`
	// OriginID / OriginClass attribute this order to the demand episode that
	// asked for it, Edge -> Core. Additive omitempty; SiblingOrderUUID
	// on ComplexOrderRequest is the exact template.
	//
	// An order arriving with no OriginID from an Edge that predates this lands
	// as an ORPHAN, not an error — see OriginClass.
	OriginID    string `json:"origin_id,omitempty"`
	OriginClass string `json:"origin_class,omitempty"`
	// BinID names the one bin a move is for: Core's bin id, as the Edge read it
	// on the move's source node. Core lifts that bin and no other, and only
	// while it stands on the source: one not there at intake is refused
	// (order.error, "not at that source"), and once it has left, a born move
	// ends skipped. 0 names no bin, and Core takes whatever stands there. Sent
	// only on a move whose decision read the bin (shingo-edge orders namedBin).
	// Additive: an older Core ignores it and lifts whatever stands there; an
	// older Edge sends none.
	// PIN: TestNamedBin_EveryClaimRefusesTheBinOnceItHasLeft
	BinID int64 `json:"bin_id,omitempty"`
	// QualityHoldBy asks Core to put the named bin (BinID) on quality hold,
	// attributed to this: a station sending the bin to containment. The source
	// check, the hold marker and the move's birth are one transaction, so the
	// move is born with its hold or not at all. Ignored without BinID and on
	// any type but a move. Additive: an older Core ignores it and sets no
	// marker (the move still takes the bin to containment); an older Edge
	// sends none and keeps its own hold call.
	QualityHoldBy string `json:"quality_hold_by,omitempty"`
	// QualityRelease asks Core to take the named bin (BinID) off quality hold: a
	// station sending a verified bin out of containment. In the move's birth, as
	// QualityHoldBy is, so a move that is refused leaves the hold on; one that
	// ends before a robot lifts the bin puts it back as it was. Ignored
	// without BinID and on any type but a move. Additive: an older Core ignores
	// it and leaves the hold on (the containment screen's unhold takes it off);
	// an older Edge sends none and asks for the clear by itself.
	QualityRelease bool `json:"quality_release,omitempty"`
	// Epoch is the load the named bin (BinID) held when the person pressed
	// (bins.delta_epoch): SEND TO QUALITY HOLD, VERIFY GOOD, SEND BACK and a
	// recall send it, and the order may reach Core long after. Core refuses the
	// order once the bin has been loaded or cleared since. 0 names no load, and
	// Core acts on what stands there. Additive: an older Core ignores it.
	// PIN: TestLateButtons_CoreRefusesWhatChangedSinceThePress
	Epoch int64 `json:"epoch,omitempty"`
	// HoldAt is, on a QualityRelease that names its load, when the hold the
	// person saw was put on, nil when they saw none: Core refuses to take off a
	// later one. Additive, as Epoch is.
	HoldAt *time.Time `json:"hold_at,omitempty"`
}

// Order origin classes (OrderRequest.OriginClass): how an order related to a
// demand, a create-time fact that does not change. Without them,
// `origin_id IS NULL` mixes the lost origins in with every consume-side order,
// opportunistic stage and admin action. The Edge stamps attached and
// no_demand; Core assigns orphan at intake to an order that arrives with no
// origin. Aging adds no fourth value: an aged orphan is an orphan whose
// orders.orphan_aged_at is set, beside the fact rather than inside it, and it
// is still a finding (it changes who acts, not whether). An orphan that later
// matches an open episode stays an orphan; a person reconciles it.
const (
	// OriginClassAttached: the order has an episode.
	OriginClassAttached = "attached"
	// OriginClassNoDemand: structurally originless, and stamped as such AT THE
	// CREATE SITE, where it is known. Opportunistic loader staging, unloader
	// full-ins, Core direct orders, Core spot orders. Not a finding.
	OriginClassNoDemand = "no_demand"
	// OriginClassOrphan: it should have had an episode and didn't. The only
	// class that is a finding.
	OriginClassOrphan = "orphan"
)

// OrderCancel cancels an existing order.
type OrderCancel struct {
	// OrderUUID names the order to cancel.
	OrderUUID string `json:"order_uuid"`
	// Reason is the human-readable cancellation reason, or
	// CancelReasonAcceptHalfSwap.
	Reason string `json:"reason"`
	// Actor says who decided the cancel when it was not a person at the
	// station: CancelActorEdge for the Edge's own idle rule. Core codes an
	// empty one (a person, and every older door) operator_cancelled and
	// CancelActorEdge abandoned. Additive: an older Core ignores it and codes
	// every cancel a person's.
	Actor string `json:"actor,omitempty"`
	// Intent marks a cancel that asks: the station has not ended its row and
	// waits for Core's word, which Core decides by where the order's cart is
	// (shingo-core dispatch.HandleOrderCancel). An order still on its way is
	// cancelled, and the terminal write's own order.update is the answer; one
	// whose cart is set down, or that had already ended, is not, and the answer
	// is one order.error carrying CancelRefusedSetDown or CancelRefusedEnded.
	// False: the station ended its row before it sent (an older Edge, or a raw
	// Kafka Direct envelope), and Core follows it. Additive: an older Core
	// ignores it.
	// PIN: TestHandleOrderCancel_AskingIsDecidedByWhereTheCartIs
	Intent bool `json:"intent,omitempty"`
}

// The order.error codes of Core's "cannot" to a cancel that asks
// (OrderCancel.Intent): the order is not cancelled, and Detail is the sentence a
// person reads. The station can tell the two apart: a cart set down is
// confirmed at the station; an order that had already ended is ended by Core's
// own word of it.
const (
	// CancelRefusedSetDown: the order's cart is set down where the order takes
	// it (the order reads delivered, or its cart stands on its final drop with
	// the order's claim released), so there is nothing left to stop.
	CancelRefusedSetDown = "cancel_refused_set_down"
	// CancelRefusedEnded: the order had already ended another way (confirmed,
	// failed or skipped).
	CancelRefusedEnded = "cancel_refused_ended"
)

// CancelActorEdge is OrderCancel.Actor on a cancel the Edge decided itself, not
// a person at it: the robots it sends back from a line idle past its hour
// (shingo-edge/engine/idle_cancel.go).
const CancelActorEdge = "edge"

// CancelReasonAcceptHalfSwap marks a supply-leg cancel where the operator
// accepted the half-swap: the partner evac the fleet has committed is not
// cancelled in response, since Core cannot recall a robot mid-drive. Core's
// swap-peer unwind switches on this exact reason; every other reason keeps
// the fail-closed peer cancel. Only an Edge from before its Accept Half-Swap
// button was removed sends it; Core reads it for such an Edge.
const CancelReasonAcceptHalfSwap = "accept_half_swap"

// CancelReasonAbandonedPrefix opens the reason of a cancel made because an
// order waited too long, not because anyone asked. The Edge's idle rule
// writes it (CancelReasonLineIdle); a Core before v0.9.0 also wrote it, from a
// stuck-order sweep, and no current Core does. The Edge reads it on a cancel
// Core sends and holds the position's auto-reorder idle rather than for a
// retry (shingo-edge/orders.coreCancelHold); from a current Core that cancel
// is the echo of the Edge's own idle cancel.
const CancelReasonAbandonedPrefix = "abandoned:"

// CancelReasonLineIdle is the reason of the Edge's own cancel of the robots
// parked at a line that has counted no part for its idle hour
// (shingo-edge/engine/idle_cancel.go). It opens CancelReasonAbandonedPrefix,
// so a reader of the prefix files it as a wait given up, not a person's stop.
const CancelReasonLineIdle = CancelReasonAbandonedPrefix + " line idle"

// OrderReceipt confirms delivery acceptance.
type OrderReceipt struct {
	// OrderUUID names the delivered order.
	OrderUUID string `json:"order_uuid"`
	// ReceiptType is "confirmed", the only value an Edge sends.
	ReceiptType string `json:"receipt_type"`
	// FinalCount is the quantity actually received, which may differ from the
	// quantity ordered.
	FinalCount int64 `json:"final_count"`
}

// OrderRedirect changes the delivery destination.
type OrderRedirect struct {
	// OrderUUID names the order to redirect.
	OrderUUID string `json:"order_uuid"`
	// NewDeliveryNode is the new destination node's name.
	NewDeliveryNode string `json:"new_delivery_node"`
}

// --- Order payloads: Core -> Edge ---

// OrderAck confirms order acceptance.
type OrderAck struct {
	// OrderUUID echoes the edge's order UUID.
	OrderUUID string `json:"order_uuid"`
	// ShingoOrderID is Core's own id for the order.
	ShingoOrderID int64 `json:"shingo_order_id"`
	// SourceNode is the node Core chose as the source, when it has one.
	SourceNode string `json:"source_node,omitempty"`
}

// OrderWaybill assigns a robot.
type OrderWaybill struct {
	// OrderUUID is the edge's order UUID.
	OrderUUID string `json:"order_uuid"`
	// WaybillID is the fleet vendor's transport order id.
	WaybillID string `json:"waybill_id"`
	// RobotID is the assigned robot.
	RobotID string `json:"robot_id,omitempty"`
	// ETA is the estimated time of arrival: RFC 3339, or free text.
	ETA string `json:"eta,omitempty"`
}

// OrderUpdate provides a status change.
type OrderUpdate struct {
	// OrderUUID is the edge's order UUID.
	OrderUUID string `json:"order_uuid"`
	// Status is the order's status at Core (a Status value).
	Status string `json:"status"`
	// Detail is a human-readable status detail.
	Detail string `json:"detail,omitempty"`
	// ETA is the updated estimated time of arrival, when there is one.
	ETA string `json:"eta,omitempty"`
	// QueueReason is Core's orders.queue_reason while Status is "queued", e.g.
	// "no bin of requested payload in node group AMR Supermarket"; Core sends it
	// when the wait changes (dispatch.WriteQueueDetail). The Edge keeps one only
	// while the order waits and clears it on every other status, so the absent
	// field is never read as a clear (an absent and an empty omitempty field
	// look alike). PIN: TestHandleOrderUpdate_ClearsQueueReasonOnceMoving
	QueueReason string `json:"queue_reason,omitempty"`
	// QueueCode is the structured category behind QueueReason (protocol.QueueCode),
	// stored beside it by the Edge. Additive: an older Edge ignores it; a new
	// Edge with an older Core sees "" and falls back to the sentence.
	QueueCode string `json:"queue_code,omitempty"`
	// ErrorCode is the code Core failed the order with (a TermCode value, as on
	// OrderError), on an update whose Status is "failed": Core's lifecycle
	// writes it with the status (dispatch.LifecycleService.FailWithRef).
	// Absent on every other status, on a failure Core gave no code, and from an
	// older Core. The Edge reads it to clear a changeover drop whose removal
	// found no bin to take (TermNoBin, TermNoSourceBin) rather than show it as
	// an error. Additive: an older Edge ignores it.
	ErrorCode string `json:"error_code,omitempty"`
	// RobotID is the robot Core holds for the order when it sends the update
	// (orders.robot_id, or the fleet's robot on a vendor-status push). The
	// waybill names the robot on its first assignment only, so a robot that
	// changes later reaches the Edge on the next update that carries this.
	// Empty when Core holds none, and an empty one is absent, not a clear: the
	// Edge keeps the robot it has. Additive: an older Edge ignores it.
	RobotID string `json:"robot_id,omitempty"`

	// The fault fields below are set only while Status is "faulted": what the
	// Edge board needs to show a live fault line without asking again. They
	// do not reuse QueueReason/QueueCode, which are queued-only on the wire and
	// in the Edge's schema. The Edge keeps them only while the order is
	// faulted and clears them on any other status, never on a pushed zero.
	// PIN: TestHandleOrderUpdate_ClearsTheFaultClockOnceMoving

	// FaultSince is when the order faulted: the faulted history row's
	// created_at, not orders.updated_at, which the vendor poll rewrites.
	// The Edge ticks its clock from this.
	FaultSince *time.Time `json:"fault_since,omitempty"`
	// FaultDeadline is when Core gives up (FaultSince + config fault_grace).
	// A live config change mid-grace drifts it, which is acceptable for a
	// countdown and beats the poller's copy, which does not survive a restart.
	FaultDeadline *time.Time `json:"fault_deadline,omitempty"`
	// FaultNoticeAfterS is Core's threshold in whole seconds (config
	// rds.fault_notice_after), echoed so the Edge flips its sentence from
	// "Replanning" to "Fault" as its clock passes it, without owning the rule
	// or waiting for another push; no Edge release reads a notice Core decided,
	// and an older Core's fault_notice key is dropped by the decoder. Whole
	// seconds because a browser does millisecond arithmetic on it.
	FaultNoticeAfterS int `json:"fault_notice_after_s,omitempty"`
	// FaultRef is the fleet's reason, the reference stored on the faulted
	// history row; nil when the fleet gave none, the common case. The reference
	// crosses, not the sentence: Detail is written as the order faults, under
	// the threshold, so it reads "Replanning" and no later push reveals the
	// reason. With the ref the Edge calls FormatFaultSentence, Core's own code,
	// and crosses the threshold on its own clock.
	FaultRef *TermRef `json:"fault_ref,omitempty"`
	// Version is the order's version at Core when this was written
	// (orders.version): one counter, bumped in the same statement as every
	// write Core tells the station about (its status, its robot, its wait).
	// A station applies a message only when its version is newer than the
	// one it last applied, so a late or repeated copy cannot move the row
	// back. Every order Core holds is at 1 or more; 0 (absent) is an older
	// Core that does not version, and the station then applies as it always
	// did. Additive: an older Edge ignores it.
	Version int64 `json:"version,omitempty"`
	// Steps is the order's plan, sent when Core changes a live order's plan
	// in a way the station's copy should follow (Core's plan-change door);
	// nil on every other update, and nil is not a clear. The station keeps
	// its own copy of the steps and decides from it, so it is sent the steps,
	// not a destination. Additive: an older Edge ignores it.
	Steps *OrderSteps `json:"steps,omitempty"`
}

// OrderSteps is an order's plan as the station sees it, on an OrderUpdate.
type OrderSteps struct {
	// Steps is the plan with Core's own waits left out (a lane's, a turn's, a
	// vacate's, a settle's): the steps the station built, as Core now holds
	// them.
	Steps []ComplexOrderStep `json:"steps"`
	// Done is how many of Steps the fleet has finished. The steps still to
	// run are Steps[Done:].
	Done int `json:"done"`
}

// OrderDelivered signals fleet delivery complete. It closes the order; the
// carrier Core placed is bound by its BinLanded, never by this message.
type OrderDelivered struct {
	// OrderUUID is the edge's order UUID; for a dig's retrieve leg, the leg's
	// parent, the station's order, as on BinPickedUp. The parent never goes to
	// the fleet itself, so the station's order is told delivered once.
	OrderUUID string `json:"order_uuid"`
	// DeliveredAt is when the fleet reported the physical delivery.
	DeliveredAt time.Time `json:"delivered_at"`
	// BinID is the Core id of the carrier the order delivered: the order's
	// one cart, wherever it rests, or, for an order that carries several, the
	// cart its plan sets down last at the process node. BinDestNode says
	// where it rests. Nil when the order carries no cart at delivery, or when
	// no cart of a multi-bin order rests at the process node. The Edge checks
	// it against the carrier bound at that seat when it rests there.
	BinID *int64 `json:"bin_id,omitempty"`

	// DeliveryNode is the Core dot-name of the destination, set on every order,
	// so the Edge can find the seat to check by name when it holds no row for
	// the order or a row with no process node. An order with no requester goes
	// to every Edge (StationBroadcast). Additive: an older Edge ignores it.
	DeliveryNode string `json:"delivery_node,omitempty"`

	// BinDestNode is the Core dot-name of the node BinID's cart comes to rest
	// at. For a swap it is the authoritative per-bin landing node, unlike
	// DeliveryNode (the last dropoff — the supermarket for the evac leg) or a
	// steps-derived final dropoff. The Edge's check applies when BinDestNode
	// equals its process node's CoreNodeName. Empty from an older Core for a
	// single-cart order, which the Edge then gates on its steps' final dropoff
	// or DeliveryNode.
	BinDestNode string `json:"bin_dest_node,omitempty"`
}

// BinPickedUp says a robot has lifted bin BinID from Location
// (SubjectBinPickedUp, Core to Edge), written in the transaction that moved
// the bin to transit: Epoch is the cart's generation, which a lift does not
// change (0 from an older Core), and PickedUpAt the lift's time, which no
// Edge reads (an older Core's lifted_at for a streamed bin). It goes to
// the lifting order's station and to each station claiming the seat the bin
// left (Core's service.pickupStations). OrderUUID is the lifting order's, or a
// dig retrieve leg's parent's; a leg that only moves a blocker names no order
// station. Each Edge whose seat at Location holds the bin leaves it, and the
// order's Edge works the order (shingo-edge HandleBinPickedUpMessage).
// PIN: TestDigLegNotices_TheRetrieveLegSpeaksAsTheStationsOrder
// PIN: TestLift_ThePickupReachesEveryStationClaimingTheSeat
type BinPickedUp struct {
	OrderUUID  string    `json:"order_uuid"`
	BinID      int64     `json:"bin_id"`
	Location   string    `json:"location"`
	PickedUpAt time.Time `json:"picked_up_at"`
	Epoch      int64     `json:"epoch,omitempty"`
	// PlacedSeq is the lift's placement stamp: a bin_placement_seq value drawn
	// in the lift's own UPDATE, so it is after the stamp of the landing that
	// put the carrier where it was lifted and before the stamp of any landing
	// that brings it back (BinLanded.PlacedSeq). A seat bound at a newer stamp
	// holds a landing this lift did not end. 0 (absent) is no stamp: an older
	// Core, or a pickup retry that moved nothing. An older Edge ignores the key.
	// PIN: TestLift_ThePickupCarriesTheLiftsOwnStamp
	PlacedSeq int64 `json:"placed_seq,omitempty"`
}

// BinLanded tells the station that binds at CoreNodeName that bin BinID came to
// rest there (SubjectBinLanded). Core writes it as an outbox row in the
// transaction that moved the bin, so it exists exactly when the move does (a
// reseat or a seat repair, which moves nothing, writes it in the transaction
// that locked the bin's row); it is the one message that binds a carrier Core
// placed (order.delivered binds nothing). Count and Epoch are the bin's uop_remaining and delta_epoch as that
// transaction left them; PayloadKnown false is a part Core does not know, which
// the Edge records as unknown, not as the previous occupant's. OrderUUID is the
// drop's order, empty for none, and for a dig's retrieve leg its parent's, as
// on BinPickedUp.
// PIN: TestH5_ADeliveredFromALandingCoreBindsNothing
type BinLanded struct {
	BinID        int64  `json:"bin_id"`
	CoreNodeName string `json:"core_node_name"`
	Count        int    `json:"count"`
	Epoch        int64  `json:"epoch"`
	PayloadCode  string `json:"payload_code,omitempty"`
	PayloadKnown bool   `json:"payload_known"`
	OrderUUID    string `json:"order_uuid,omitempty"`
	// PlacedSeq is the placement stamp: a value of Core's bin_placement_seq
	// taken in the arrival's own UPDATE (a reseat's, after its lock on the
	// bin), so it grows with every placement. A seat repair's (Repair) draws
	// none: it carries the stamp of the placement that put the cart at the
	// node, 0 where the node has none. The seat keeps the stamp of the landing
	// it last bound and refuses one not newer, so a redelivered or overtaken
	// landing is harmless (the Edge has no inbound dedup, and this subject
	// never expires). A stamp, not a clock, because a clock can step.
	// PIN: TestPinD10_AnOlderLandingDoesNotDisplaceANewerCarrier
	PlacedSeq int64 `json:"placed_seq"`
	// Repair is set on a seat repair's landing (AskSeatRepair) alone: what the
	// asking seat held, echoed from the ask. Such a landing carries the stamp
	// of the placement that put the cart there, never a fresh one, so it
	// outranks no move Core made after it; the Edge binds it only at the seat
	// whose held ask saw this, only while the seat still holds what it saw,
	// at a seat whose stamp equals its own as well as at one with an older
	// stamp, writing the stamp when it carries one (0: none, and the seat's
	// stays). Absent on every other landing; an older Edge never asks the
	// kind, so never gets one.
	// PIN: TestRepairLanding_NeverOutranksAMove, TestSeatRepair_TheLandingCarriesThePlacementsStampAndNamesWhatTheSeatSaw
	Repair *SeatSaw `json:"repair,omitempty"`
}

// BinReturn tells a station what became of a bin its cancelled or failed order
// left on a robot's deck or short of its last drop. Sent on SubjectBinReturn,
// keyed by that order's uuid, for each step of the bin's way home: held, while
// no return could be made for it; returning, when the return order is
// dispatched or parked; then returned, when it completed, or held, when it
// ended without placing the bin.
// Destination is where the return takes the bin and Reason the hold's
// sentence, which says where the bin is when Core knows (on a robot, or set
// down at a node): display text the Edge stores and shows, and decides nothing
// from.
type BinReturn struct {
	OrderUUID   string    `json:"order_uuid"`
	BinLabel    string    `json:"bin_label"`
	PayloadCode string    `json:"payload_code,omitempty"`
	State       string    `json:"state"`
	Destination string    `json:"destination,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	At          time.Time `json:"at"`
}

// BinReturn states. returned is final; between the other two the Edge shows the
// one with the later At.
// PIN: TestUpsertBinReturn_OutOfOrderArrivalKeepsTheFinalState
const (
	BinReturnReturning = "returning"
	BinReturnReturned  = "returned"
	BinReturnHeld      = "held"
)

// OrderError signals order failure.
type OrderError struct {
	// OrderUUID is the edge's order UUID.
	OrderUUID string `json:"order_uuid"`
	// ErrorCode is the machine-readable error category: a TermCode value when
	// the order reached a terminal status, or the refusing door's own code
	// (invalid_state, not_found, redirect_failed, ...) when Core refused the
	// message.
	ErrorCode string `json:"error_code"`
	// Detail is the human-readable error description.
	Detail string `json:"detail"`
	// Rows is Core's current bins rows for the nodes the refusal is about (a
	// move's source, when its named bin is not there), for the Edge to write
	// into its bins copy before it shows Detail. Absent on every other error;
	// an older Edge ignores it.
	Rows []NodeBinsRow `json:"rows,omitempty"`
}

// OrderSkipped signals an order reached the terminal "skipped" state: the
// work was not needed, distinct from a failure (for one, a complex order
// whose pickup nodes hold no bin, or a move whose named bin has left its
// source). Core sends it from the skip event (engine wiring). Its shape
// mirrors OrderError so the handlers stay parallel.
type OrderSkipped struct {
	// OrderUUID is the edge's order UUID.
	OrderUUID string `json:"order_uuid"`
	// ErrorCode is the terminal code (a TermCode value) the skip ended with.
	ErrorCode string `json:"error_code"`
	// Detail is the human-readable reason.
	Detail string `json:"detail"`
}

// OrderCancelled confirms order cancellation.
type OrderCancelled struct {
	// OrderUUID is the cancelled order's UUID.
	OrderUUID string `json:"order_uuid"`
	// Reason is the cancellation reason, echoed from the cancel.
	Reason string `json:"reason"`
	// PreviousStatus is the status Core held when it cancelled the order. No
	// station reads it: a carrier the cancel left on staging is Core's to take
	// home (shingocore's Engine.returnSetDownBins), not the station's to send
	// back. "" from an older Core, and on the cancel reply to a station's own
	// cancel request (the cancellation notice that follows it carries it).
	// Additive.
	PreviousStatus string `json:"previous_status,omitempty"`
	// Code is why: the term code Core wrote on the order's cancelled row, ""
	// when it wrote none. Additive: an older Core sends none.
	Code TermCode `json:"code,omitempty"`
	// ByPerson is who: true when a person cancelled the order (an operator's
	// cancel at the station, an admin's on Core), false when Core or the
	// system did (a swap partner's unwind, a recovery's own end, a teardown).
	// The station holds a keeper only for a person's cancel. Additive: an
	// older Core sends false.
	ByPerson bool `json:"by_person,omitempty"`
}

// --- Complex order payloads ---

// Takes says which bin a pickup of a swap or a tool change is for.
// PIN: TestTakes_EveryPickupAStationWritesSaysWhichBinItIsFor (shingo-edge)
type Takes string

const (
	// TakesOld is the line's old bin: lifted at a line position, it ends off the
	// line.
	TakesOld Takes = "old"
	// TakesNew is a bin this plan has not set down before; it ends on a line
	// position.
	TakesNew Takes = "new"
	// TakesOwn is the bin this plan set down at the same node before.
	TakesOwn Takes = "own"
	// TakesClear is what stands in the way at a node the robot is about to hold
	// at. It ends off the line, and the lift is left out where nothing stands.
	TakesClear Takes = "clear"
)

// ComplexOrderStep describes a single step in a complex (multi-leg) order.
// Node can be a concrete node name or a group node name — Core auto-detects
// and resolves groups via the group resolver.
type ComplexOrderStep struct {
	Action string `json:"action"`         // "pickup", "dropoff", "wait"
	Node   string `json:"node,omitempty"` // node or group name (Core auto-resolves groups)
	// Empty marks a pickup that fetches an empty carrier rather than a
	// payload-matching full: the produce node's "bring an empty to fill" leg.
	// On a pickup Core resolves an NGRP source to a slot holding an empty bin
	// and claims an empty carrier; ignored on a dropoff or wait. Absent or
	// false is a full retrieve, which is also what an older Core does.
	Empty bool `json:"empty,omitempty"`
	// PayloadCode is the payload this step's bin selection resolves against,
	// for this leg only; empty is the order's. A changeover swap carries the
	// outgoing payload, so its opening pickup finds the bin that is there, and
	// its refill leg names the incoming payload here, so the carrier it
	// fetches is a bin type that payload may ride on. Deploy Core first: an
	// older Core ignores it and fetches by the order's payload, on a
	// changeover the wrong carrier.
	// PIN: TestComplexOrderStep_PayloadCode_MixedVersion
	PayloadCode string `json:"payload_code,omitempty"`
	// BinID names the one bin a pickup takes: the operator's pick of a held
	// partial to finish, from the list a finish-later claim's REQUEST shows, or
	// the bin a QUALITY HOLD at a curtained line was pressed for. Core lifts
	// that bin where it stood when Core read the order, or the leg waits. 0 for
	// every other pickup, which Core sources as before.
	BinID int64 `json:"bin_id,omitempty"`
	// SpareNode names the kept spot the bin a pickup fetches may already stand
	// on. Core takes it there when a right one stands on it as the robots are
	// sent, waits for one on its way, and otherwise fetches from Node. Ignored
	// on a dropoff or wait. An older Core ignores it: the swap comes from the
	// source, and stages at the spot like any staging.
	// PIN: TestComplexOrderStep_SpareNode_MixedVersion
	SpareNode string `json:"spare_node,omitempty"`
	// ElseFrom names where a pickup's bin is fetched from when none is at Node
	// and none is on its way there; Empty and PayloadCode say which bin. An
	// index swap's lift off the back position names it, and so does the lift
	// that brings a tool change's bin back. Ignored on a dropoff or wait. An
	// older Core ignores it: a steady swap's back is fetched for as before, and
	// any other such pickup waits for a bin at Node.
	// PIN: TestComplexOrderStep_ElseFrom_MixedVersion
	ElseFrom string `json:"else_from,omitempty"`
	// Takes says which bin this pickup is for, and Core fits the plan to the
	// floor by it. Core makes a clearing lift for a bin in the way, and takes
	// that bin home, whatever set-down follows; it leaves the two out where no
	// bin stands, or the one the order's own fetch takes (SpareNode). On a pickup
	// only. Blank from an older station: Core fills it in. An older Core ignores
	// it: a clearing lift takes the order's part there, or waits for it.
	// PIN: TestComplexOrderStep_Takes_MixedVersion
	Takes Takes `json:"takes,omitempty"`
	// WaitKind declares who may advance a wait step, so a station can tell a
	// wait it owns (one an operator ends) from one only Core advances, and
	// Core's release fence keys on the same stamp. Values are WaitKindStation
	// and, on a plan Core authors, WaitKindLane, WaitKindVacate and
	// WaitKindTurn, all Core's; they are declared once, in waitkind.go. Empty
	// is not another kind: it is an order authored before the field, read as
	// station-owned.
	WaitKind string `json:"wait_kind,omitempty"`
	// Purpose names the station decision a station wait belongs to: which
	// RELEASE lets the robot past it (the Edge's release.Purpose: swap, ready,
	// tooling_done). The Edge authors it with the wait. Core leaves a swap's
	// wait out when the line holds no bin to swap, and never another's. Absent
	// on a lane wait and on any step that is not a wait.
	// PIN: TestFit_IsTheEdgesPlanOrADifferenceWrittenDown
	Purpose string `json:"purpose,omitempty"`
	// ExclusiveSlot declares that this dropoff lands on a node that holds one
	// bin at a time, so Core reserves it before the robot is sent. Core gates
	// a dropoff by node role (a storage slot: storageDropoffOf in
	// shingo-core/dispatch/store_slot.go); a staging node is a parentless
	// station, and only the Edge's cell config knows it is staging, so without
	// this flag two orders can take it. Ignored on a pickup or wait; absent
	// leaves the dropoff ungated, as an older Core does. It should not be set
	// on a line node: a two-robot supply leg delivers to a line node its
	// sibling evac clears, and gating that deadlocks the pair.
	// PIN: TestDeclaredStagingDropoffIsReserved
	ExclusiveSlot bool `json:"exclusive_slot,omitempty"`
}

// ComplexOrderRequest is a multi-step transport order from edge.
type ComplexOrderRequest struct {
	// OrderUUID is the order's id, a UUID v4 the edge generates.
	OrderUUID string `json:"order_uuid"`
	// PayloadCode is the payload Core sources material by.
	PayloadCode string `json:"payload_code,omitempty"`
	// PayloadDesc is a human-readable description of the payload.
	PayloadDesc string `json:"payload_desc,omitempty"`
	// Quantity is the number of items or units asked for.
	Quantity int64 `json:"quantity"`
	// Priority: higher is more urgent; 0 by default.
	Priority int `json:"priority,omitempty"`
	// ProcessNode is OrderRequest.ProcessNode, the press the order serves:
	// same tag, same meaning. A multi-step order's steps name its pickups and
	// drops, and the press is what tells Core which of them is the line: it
	// picks the bin claimed there as the order's cart and reads it for the
	// late-bind manifest fallback at release.
	ProcessNode string `json:"process_node,omitempty"`
	// Steps are the order's steps, executed in sequence.
	Steps []ComplexOrderStep `json:"steps"`
	// SiblingOrderUUID is the edge UUID of the other leg of a coordinated
	// pair. Both legs carry it (the Edge mints both uuids before it creates
	// either), and Core links both rows on ingest (LinkSiblingsByEdgeUUID) and
	// forms the pair from either leg's pointer alone (coordinatedPairLegs);
	// the death rule resolves the survivor (HandleSwapPeerTerminal). Empty for
	// a non-swap order and for a relay, whose second leg collects what the
	// first delivers (shingo-edge stageSteps): a pair at Core would hold the
	// feeder for a collector that cannot source until it has gone. Which leg
	// is created first is not a role; a leg's role comes from its steps
	// (legTakesLineBin in Core's dispatch package).
	SiblingOrderUUID string `json:"sibling_order_uuid,omitempty"`
	// KeyRoute and KeyTask are SEER robot-selection hints Core carries to
	// fleet.CreateOrderRequest (see that type for the vendor semantics). The
	// Edge sends KeyRoute from the claim's routing and sends no KeyTask; both
	// are empty until a claim configures them. Additive: an older Core ignores
	// them.
	KeyRoute []string `json:"key_route,omitempty"`
	KeyTask  string   `json:"key_task,omitempty"`
	// RemainingUOP has OrderRequest.RemainingUOP's meaning. No Edge sets it on
	// a complex order.
	RemainingUOP *int `json:"remaining_uop,omitempty"`
	// OriginID / OriginClass attribute this order to the demand episode that
	// asked for it, as on OrderRequest. Both legs of a swap pair carry the same
	// OriginID: one request (Engine.sendSwap) is one demand served by two order
	// rows, and counting two would read every swap-mode episode twice high.
	OriginID    string `json:"origin_id,omitempty"`
	OriginClass string `json:"origin_class,omitempty"`
	// QualityHoldBy is OrderRequest.QualityHoldBy for the bin a pickup names
	// (ComplexOrderStep.BinID): a station sending a bin to containment off a line
	// with a light curtain, whose order waits before it lifts. Core refuses the
	// order when that bin no longer stands where the pickup names, as it refuses a
	// move's, and when no pickup names a bin. Additive, as there.
	QualityHoldBy string `json:"quality_hold_by,omitempty"`
	// Epoch is OrderRequest.Epoch for the bin QualityHoldBy holds.
	Epoch int64 `json:"epoch,omitempty"`
}

// UOPDispositionKind names the operator's release-time intent, one per
// release button:
//
//   - DispositionPullParts      — parts pulled to lineside (Captures).
//   - DispositionReleasePartial — the bin still holds Count parts and returns
//     with its manifest.
//   - DispositionReleaseEmpty   — the bin is empty; its manifest clears.
//
// It rides beside OrderRelease.RemainingUOP and does not replace it: Core
// writes the manifest from RemainingUOP (nothing when it is nil), and the
// kind picks only the audit row's tag and the override audit.
type UOPDispositionKind string

const (
	DispositionPullParts      UOPDispositionKind = "pull_parts"
	DispositionReleasePartial UOPDispositionKind = "release_partial"
	DispositionReleaseEmpty   UOPDispositionKind = "release_empty"

	// DispositionReleaseUnderpack: the operator declares the bin empty while
	// the tracked count is still positive (a bin labelled 1200 held 1190).
	// On the wire it is DispositionReleaseEmpty (RemainingUOP = &0, manifest
	// cleared), but the audit row is tagged released_underpack and carries
	// the expected count, so the missing inventory can be trended.
	DispositionReleaseUnderpack UOPDispositionKind = "release_underpack"
)

// UOPDisposition is the structured release-time disposition beside
// OrderRelease.RemainingUOP. Count means something only for
// DispositionReleasePartial (the operator's "this bin has N left"), Captures
// (part number to quantity) only for DispositionPullParts.
//
// CountSuggested and CapturesSuggested are what the system would have sent
// without the operator: the runtime and manifest as the release modal
// opened. Core records an override when Count differs from CountSuggested
// (BinManifestService.AuditReleaseOverride), so a mislabelled bin or a
// miscount leaves evidence; nil, as from an older Edge, records none.
type UOPDisposition struct {
	Kind              UOPDispositionKind `json:"kind"`
	Count             int                `json:"count,omitempty"`
	Captures          map[string]int     `json:"captures,omitempty"`
	CountSuggested    *int               `json:"count_suggested,omitempty"`
	CapturesSuggested map[string]int     `json:"captures_suggested,omitempty"`
	// LogEra and LogID name the RELEASE's row in the Edge's station log,
	// written in the transaction that wrote the count, and Gen the generation
	// the seat held as the count was read; zero for none. Core reads LogEra
	// and LogID as the anchor of the count the release declares
	// (service.ReleaseFence.Log); it reads no Gen. Additive: an older Core
	// ignores them.
	LogEra int64 `json:"log_era,omitempty"`
	LogID  int64 `json:"log_id,omitempty"`
	Gen    int64 `json:"gen,omitempty"`
}

// OrderRelease signals that a staged (dwelling) order should resume.
//
// RemainingUOP late-binds the manifest of the cart the order lifts off the
// line, at the operator's release click (dispatch syncManifestForRelease,
// through BinManifestService.SyncOrClearForReleasedFenced):
//
//   - nil = no manifest change
//   - 0   = clear the manifest (the bin is empty, NOTHING PULLED)
//   - >0  = set the count, keep the manifest (a partial, SEND PARTIAL BACK)
//
// Disposition is the same intent as a typed kind (UOPDisposition). CalledBy
// is the operator's identity for Core's bin audit; empty from a system path,
// which Core records as "system".
type OrderRelease struct {
	// OrderUUID names the staged order to release.
	OrderUUID    string          `json:"order_uuid"`
	RemainingUOP *int            `json:"remaining_uop,omitempty"`
	Disposition  *UOPDisposition `json:"disposition,omitempty"`
	CalledBy     string          `json:"called_by,omitempty"`
	// StationWait is the echo: the station wait this release is for, as
	// OrderStaged.StationWait numbered it. Core applies a release only for the
	// station wait its wait_index points at, parked there or driving to it;
	// any other is a logged no-op. Absent is an Edge that predates it, and
	// Core judges the release by the order's state instead
	// (releasedPastStationWait).
	StationWait *int `json:"station_wait,omitempty"`
	// AsOf fences the bin's count stream at the declaration, from an Edge
	// before the station log: RemainingUOP is the count as of this point in
	// the station's (bin, epoch) delta stream. Core writes the declared count
	// with no generation bump and moves its dedup cursor for the scope to it,
	// so a delta flushed before the release and delivered after it is skipped
	// (its count is in the declaration). An Edge on the log sends none and
	// names its RELEASE row on the disposition, at which Core applies the count
	// with no bump; with neither, Core bumps the generation at the release.
	AsOf *ReleaseFence `json:"as_of,omitempty"`
	// HoldUnsettled marks a release from an Edge that keeps a release Core
	// holds: when the fleet does not answer whether it took the segment, Core
	// takes the release, says so (OrderStaged, WaitKindSettle) and asks the
	// fleet again; with nothing settled five minutes from the press, it hands
	// the release back with invalid_state under this release's envelope id.
	// False (an older Edge): Core answers an outcome not known with
	// invalid_state at once, and the Edge rolls its release back. Additive: an
	// older Core ignores it.
	HoldUnsettled bool `json:"hold_unsettled,omitempty"`
}

// ReleaseFence is the stream position a release's declared count is as of
// (OrderRelease.AsOf). AsOfSeq is the last seq the Edge allocated for the
// scope (BinID, Epoch); AsOfNet is the scope's flushed running net plus what
// the accumulator holds unflushed, read in one instant with the count write,
// by an Edge before the station log. AsOfAt is the Edge's window clock at that
// read: Core moves the scope's applied window end there too, so a late
// pre-release delta reads as late (skipped), not as a counter that went
// backward (an edge_rollback, which would end the generation).
type ReleaseFence struct {
	BinID   int64     `json:"bin_id"`
	Epoch   int64     `json:"epoch"`
	AsOfSeq int64     `json:"as_of_seq"`
	AsOfNet int64     `json:"as_of_net"`
	AsOfAt  time.Time `json:"as_of_at"`
}

// OrderStaged notifies edge that an order is dwelling at a staging node.
type OrderStaged struct {
	// OrderUUID is the edge's order UUID.
	OrderUUID string `json:"order_uuid"`
	// Detail is a human-readable status detail.
	Detail string `json:"detail,omitempty"`
	// StationWait is the wait's ordinal among the order's STATION waits (0 is
	// the first). Both sides agree on it, where the raw wait index does not:
	// Core splices lane waits into a plan and the Edge's copy has none. Absent
	// at a lane wait, and from a Core that predates it.
	StationWait *int `json:"station_wait,omitempty"`
	// WaitKind is the wait's owner: WaitKindStation, or a Core kind —
	// WaitKindLane; WaitKindVacate when the station has released and Core
	// holds the leg until a bin leaves the node it drops on; WaitKindTurn when
	// Core holds it until the robot's table is turned; WaitKindSettle when Core
	// holds a release the fleet did not answer for (IsCoreWaitKind).
	WaitKind string `json:"wait_kind,omitempty"`
}

// --- Origination payloads: Edge -> Core ---

// OrderIngestRequest reports a produced (filled) bin so Core records its
// manifest: a manifest-only inventory write that sets and confirms the bin's
// payload and count and dispatches nothing. Core finds the bin by BinID,
// else by BinLabel (a manual ingest: a person scanned a real tote), else by
// what stands at SourceNode.
type OrderIngestRequest struct {
	// OrderUUID is a UUID v4 per message, a correlation id only: an ingest
	// creates no order.
	OrderUUID string `json:"order_uuid"`
	// PayloadCode is the payload whose manifest the bin is booked under.
	PayloadCode string `json:"payload_code"`
	// BinLabel is the label of the bin to ingest (a manual ingest: a person
	// scanned a real tote). Blank: Core resolves the bin by SourceNode.
	BinLabel string `json:"bin_label"`
	// BinID pins the exact Core bin (0 = absent → BinLabel/SourceNode
	// resolution). Exists for the release-time produce manifest: by the time
	// Core processes a deferred ingest, a press-index R2 may already have
	// indexed the fresh tote onto the position the manifest's tote occupied,
	// so resolve-by-node would credit the wrong bin. Edge passes the runtime's
	// active bin id, which Core itself seeded at delivery.
	BinID int64 `json:"bin_id,omitempty"`
	// BinEpoch fences the ingest to one life of the bin: Core applies it only
	// while the bin's delta_epoch still equals it, and refuses it with an
	// audit row otherwise. The ingest neither expires nor dead-letters, so a
	// late one must not re-stamp a bin that has since been emptied and
	// refilled. 0 = absent (the manual HTTP door), today's behaviour.
	BinEpoch int64 `json:"bin_epoch,omitempty"`
	// SourceNode is where the filled bin is parked; required when BinLabel is
	// blank, since Core then resolves the bin from what stands there.
	SourceNode string `json:"source_node"`
	// Quantity is the measured count of the bin, in the bin's count
	// (ManifestItem); 0 is an empty bin, and Core refuses a negative.
	Quantity int64 `json:"quantity"`
	// Manifest lists the bin's items explicitly; absent, Core uses the
	// payload's manifest template.
	Manifest   []IngestManifestItem `json:"manifest,omitempty"`
	ProducedAt string               `json:"produced_at,omitempty"` // RFC3339 timestamp from Edge at cell completion
	// DeclaredQty is the count a station's RELEASE FULL declared for a bin it
	// counted below its pack; 0 is no declaration (an older Edge, or not a
	// station's FULL). Quantity stays the counted number. With one, Core writes
	// the count and stamps the bin to the pack of the part it books it under
	// (release_declared_full) in one transaction, with a row naming who
	// declared it; a pack at or below the count stamps nothing, and no pack
	// books the count with a no_pack row. An older Core ignores it and books
	// the counted number.
	DeclaredQty int64 `json:"declared_qty,omitempty"`
	// CalledBy names who declared the bin full, for the stamp's row.
	// Meaningful only with DeclaredQty.
	CalledBy string `json:"called_by,omitempty"`
	// OrderID is the Edge UUID of the DEPARTING order (the value Core stores
	// as that order's edge_uuid), not this message's id: OrderUUID above is a
	// fresh uuid per ingest message. Core resolves it to its own order id only
	// when it writes a stamp, and when it cannot, writes the row with no order
	// id and says so in the row's detail.
	OrderID string `json:"order_id,omitempty"`
	// LogEra and LogID name the row of the Edge's station log the count was
	// read at: the log's head in the transaction that closes the seat (the
	// RELEASE's row), read under the count lock, so the count should hold
	// every stroke at or below it and none above it; zero for none (the manual
	// door, an older Edge), and Core anchors the count itself, as one made at
	// Core. Core reads them as the anchor of the count the ingest declares
	// (audit.LogAnchor); an older Core ignores them and books the same count.
	// PIN: TestFinalize_TheIngestIsAnchoredAtTheRowThatClosedTheSeat
	// PIN: TestApplyIngestManifest_TheCountIsAnchoredAtTheRowItNames
	// PIN: TestPeerWire_AnAddedKeyIsTodaysAndThePeersIgnoreIt
	LogEra int64 `json:"log_era,omitempty"`
	LogID  int64 `json:"log_id,omitempty"`
}

// IngestManifestItem describes a single item in an ingest manifest.
type IngestManifestItem struct {
	PartNumber  string `json:"part_number"`           // the part's identifier
	Quantity    int64  `json:"quantity"`              // the count of this part
	Description string `json:"description,omitempty"` // a human-readable part description
}

// --- Node list data schemas ---

// NodeListRequest is sent by edge to request the core's node list.
//
// SceneRevision is the revision of the scene geometry the Edge already holds
// (see NodeListResponse.SceneRevision). Core answers a matching revision with
// names only and leaves the geometry off; anything else — a stale revision, an
// empty one, or an older Edge that never sends the field — gets the full
// geometry. Additive: an older Core ignores the field and sends what it always
// sent.
type NodeListRequest struct {
	SceneRevision string `json:"scene_revision,omitempty"`
}

// NodeInfo describes a single node in the core's node list.
type NodeInfo struct {
	// Name is the node's name.
	Name string `json:"name"`
	// NodeType is the node type code (NGRP, LANE); empty for a physical node.
	NodeType string `json:"node_type"`
	// Kanban is true for a group Core keeps a level of empties in (a group
	// with a level), so the Edge can refuse that group as a full-bin
	// source when a claim is saved, as Core refuses it for a loader. Omitted when
	// false, and an older Core never sends it: absent reads as false, so an Edge
	// talking to such a Core refuses nothing on this account.
	Kanban bool `json:"kanban,omitempty"`
	// AcceptsPartials marks a window of a loader whose windows take partly
	// filled carriers (accept_partials), and every group above one. A claim's
	// partial home may not be one: the two say opposite things about the same
	// carriers. False for every other node, and from a Core predating the field.
	AcceptsPartials bool `json:"accepts_partials,omitempty"`
	// ClaimedBy names the other stations that claim this physical node (a
	// claim's own position or a paired one), by display name, comma separated.
	// The positions picker greys the node with it, and the Edge refuses a claim
	// naming it unless a claim of its own already does (shingo-edge
	// domain.CoreNodeKinds.ClaimedElsewhere). Never the receiving station
	// itself. Empty for a group, for a node only positions name, and from a
	// Core predating the field.
	ClaimedBy string `json:"claimed_by,omitempty"`
	// RefusedHolder names the stations that hold this physical node, by
	// display name, comma separated, when Core refused the receiving station's
	// claim or position here: one node, one station (shingo-core
	// plantclaims.ReplaceProcessFromStation). Core mirrors none of the
	// station's claims naming it, nor its position there, until the holder
	// lets go; the Edge then reports again unasked. The Edge's processes page
	// says so on the claim. Empty when nothing was refused here, and from a
	// Core predating the field.
	RefusedHolder string `json:"refused_holder,omitempty"`
}

// PayloadBinTypeInfo maps one payload code to one bin-type code.
// One row per (payload, bin_type) pair in payload_bin_types.
// Carried as a sibling slice on NodeListResponse so Edge can derive
// the dunnage picker options from a node's allowed payloads without
// a per-node query.
type PayloadBinTypeInfo struct {
	PayloadCode string `json:"payload_code"`
	BinTypeCode string `json:"bin_type_code"`
}

// NodeListResponse carries the core's authoritative node list, with the
// Core-owned loader config as a sibling slice, so a loader and its member
// positions arrive in one message with the topology. Every slice beside Nodes
// is additive: an older Edge ignores the unknown fields.
type NodeListResponse struct {
	// Nodes is Core's node list.
	Nodes []NodeInfo `json:"nodes"`
	// Loaders is the Core-owned bin-loader aggregate (each loader with its
	// positions and payloads), which the Edge caches in core_loaders and its
	// loader resolvers read.
	Loaders         []LoaderInfo         `json:"loaders,omitempty"`
	PayloadBinTypes []PayloadBinTypeInfo `json:"payload_bin_types,omitempty"`
	// Family is each bin type's carrier family, by bin-type code: two types are one physical
	// cart exactly when their strings are equal, and a CLEAR offers only those. Per type, not
	// per PayloadBinTypes row, because a type's family does not vary by payload. Bare markers are
	// not in it: nobody chooses one. Absent from an older Core, and an older Edge ignores it; an
	// Edge holding none does not filter its picker.
	Family map[string]string `json:"family,omitempty"`
	// ScenePoints and SceneEdges are the vendor map's own locations and the
	// drivable segments between them; the node list is only the subset of
	// points Shingo gives a job to. A key route is in the vendor's universe (a
	// plain waypoint, class LM, is its main use), so it is validated against
	// these names, not the node list, which would refuse a correct route.
	// Names come on every sync, because an older Edge's key-route validator
	// reads them off each one; the coordinates and handles, the bulk of the
	// message, come only when the request's SceneRevision does not match, and the
	// Edge keeps them durably, reads the names off them and quotes the revision
	// back.
	ScenePoints []ScenePointInfo `json:"scene_points,omitempty"`
	SceneEdges  []SceneEdgeInfo  `json:"scene_edges,omitempty"`
	// SceneRevision identifies the scene the slices above were cut from. Empty
	// when the scene could not be read in full, in which case the Edge must
	// keep whatever geometry it already has. It is a hash of the rows, not a
	// counter: two Cores, or one Core restarted, answer the same scene with the
	// same revision.
	SceneRevision string `json:"scene_revision,omitempty"`
	// PlantWide says Nodes is Core's plant-wide list: the station has no nodes of
	// its own, so Core sent every root and every physical child of a node group.
	// False for a station-scoped list (the station's own nodes) and from an older
	// Core. The Edge refuses a name its list does not hold, in a role where Core
	// picks, only from a plant-wide list: a station-scoped one leaves out names the
	// station may still route to.
	PlantWide bool `json:"plant_wide,omitempty"`
	// Digest is the FeedNodes digest of Nodes, Loaders, PayloadBinTypes, Family
	// and PlantWide as this reply carries them (NodesDigest), on every path that builds the
	// reply. An Edge holding that digest already applies none of them.
	// Absent from an older Core, whose replies apply as they always did.
	Digest string `json:"digest,omitempty"`
}

// ScenePointInfo is one location in the vendor's map. ClassName tells a
// plain waypoint ("LM") from an action point ("AP") Shingo may also know as a
// node, so a picker can offer the waypoints that lead to an action point.
//
// The geometry is pointers, not floats: (0,0) is a real position, and a bare
// float64 under omitempty would drop it as if never sent. nil is "not sent",
// a pointer to 0 is "at the origin"; a reader should never take absence for
// a coordinate.
type ScenePointInfo struct {
	InstanceName string `json:"instance_name"`
	ClassName    string `json:"class_name"`
	// PosX / PosY / Dir are the point's world coordinates and heading, present
	// only on a response that carries geometry (see NodeListResponse).
	PosX *float64 `json:"pos_x,omitempty"`
	PosY *float64 `json:"pos_y,omitempty"`
	Dir  *float64 `json:"dir,omitempty"`
}

// SceneEdgeInfo is one drivable segment, by endpoint name. The scene's real
// connectivity — what leads to what — plus, on a response that carries
// geometry, the endpoints and the segment's shape.
//
// The shape is the handles, not the class name. SEER's control columns are
// set on the Bezier classes and NULL on StraightPath, and a NULL crosses as
// nil: a segment with nil handles, or with only some of the four, is drawn as
// its chord (Core's domain.SceneEdge.Curved).
type SceneEdgeInfo struct {
	From string `json:"from"`
	To   string `json:"to"`
	// Endpoints, present only with geometry. Pointers for the same (0,0)
	// reason as ScenePointInfo.
	FromX *float64 `json:"from_x,omitempty"`
	FromY *float64 `json:"from_y,omitempty"`
	ToX   *float64 `json:"to_x,omitempty"`
	ToY   *float64 `json:"to_y,omitempty"`
	// Cubic-Bezier control handles. nil on a straight segment.
	Ctrl1X *float64 `json:"ctrl1_x,omitempty"`
	Ctrl1Y *float64 `json:"ctrl1_y,omitempty"`
	Ctrl2X *float64 `json:"ctrl2_x,omitempty"`
	Ctrl2Y *float64 `json:"ctrl2_y,omitempty"`
}

// LoaderInfo describes one Core-owned bin loader (produce) or unloader (consume)
// for the downward config sync. Carried as a sibling slice on NodeListResponse —
// NOT folded into NodeInfo — so the loader and its positions/payloads arrive
// together. The loader's identity is LoaderKey (the surrogate token); it has no
// node id of its own. Edge keys on node NAMES, so Positions carry core_node_name
// (Core resolves its position_node_id → name when building this). layout =
// shared_window | dedicated_positions; replenishment = operator | threshold.
type LoaderInfo struct {
	// Name is the loader's display name.
	Name string `json:"name"`
	// LoaderKey is the loader's identity: the opaque token Core mints from
	// bin_loaders.id as "loader:<id>". It is the Edge cache key that groups a
	// loader's windows for their shared budget and what the pooled threshold
	// signal names. The loader has no node id of its own (a multi-window loader
	// spans many nodes); its delivery targets are the member nodes in
	// Positions. The Edge holds it as domain.LoaderID, a string type.
	LoaderKey string `json:"loader_key"`
	// Role is produce (a loader) or consume (an unloader): ClaimRole's values.
	Role string `json:"role"`
	// Layout is LoaderLayoutSharedWindow or LoaderLayoutDedicatedPositions:
	// the one discriminator between a window and a dedicated position.
	Layout string `json:"layout"`
	// Replenishment is LoaderReplenishmentOperator or
	// LoaderReplenishmentThreshold.
	Replenishment string `json:"replenishment"`
	OutboundDest  string `json:"outbound_dest,omitempty"`
	InboundSource string `json:"inbound_source,omitempty"`
	// FunnelWindows restricts a shared_window loader to ONE window at a time:
	// empties funnel to its first window on a budget of 1 instead of spreading one
	// bin per window. Stated as the restriction so the zero value — which is also
	// what a Core predating this field sends — means "spread". Ignored for
	// dedicated_positions loaders.
	FunnelWindows bool `json:"funnel_windows,omitempty"`
	// LeavesBare marks the stage-1 half of a two-stage unloader: its CLEAR
	// leaves the cart with no bin on it, and Core stamps the cart's own bare
	// marker, derived from the cart's type. The Edge posts a blank code there
	// and shows a one-tap panel with no type on it: the marker is Core's
	// bookkeeping, not the operator's. False, also what an older Core sends,
	// is an ordinary unloader.
	LeavesBare bool `json:"leaves_bare,omitempty"`
	// TakesBare marks the stage-2 half of a two-stage unloader, LeavesBare's
	// mirror: its windows take the bare carts stage 1 leaves, and a person
	// there puts a bin back on. Core sets it for any loader a stage 1 names as
	// its second stage. The Edge draws its windows as an unloader's whatever
	// its role, and asks for nothing into them: stage 1 or Core's stage-2 pull
	// brings every cart. False, also what an older Core sends, is any other
	// loader.
	TakesBare bool `json:"takes_bare,omitempty"`
	// AutoPush re-pulls this unloader's next full when a CLEAR, a PUSH EMPTY or
	// its own empty-out landing frees a window. It is the loader's own setting
	// (bin_loaders.auto_push). False — also what a Core predating this field
	// sends — re-pulls nothing.
	AutoPush bool `json:"auto_push,omitempty"`
	// PulledDirectly marks a loader whose finished carriers the process pulls
	// straight off its windows (a two-stage unloader's stage 2, or any loader
	// but a stage 1): a LOAD or a CLEAR there sends the carrier nowhere,
	// quietly, and the board says it waits for the line. False, also what a
	// Core predating this field sends, is the empty-out to OutboundDest.
	PulledDirectly bool `json:"pulled_directly,omitempty"`
	// HoldLoaded marks a produce loader whose loaded carts hold until the
	// operator pushes them (or the dwell expires): the load registers, the
	// tile says holding, and no order takes the cart until the push. False,
	// also what a Core predating this field sends, holds nothing.
	HoldLoaded bool `json:"hold_loaded,omitempty"`
	// DwellMinutes is HoldLoaded's safety net, in minutes: the cart
	// auto-releases this long after a load with no push. Zero, also what a
	// Core predating this field sends, reads as the default 5.
	DwellMinutes int `json:"dwell_minutes,omitempty"`
	// BoardHidesIdle: the station's board leaves off cards and homes with
	// nothing to do (an operator-ordered station still shows an empty spot).
	// BoardShowsAllParts: the board lists every part the station takes, not
	// only what a running style needs. Display only. A Core predating these
	// fields sends both false, so deploy Core first.
	BoardHidesIdle     bool `json:"board_hides_idle,omitempty"`
	BoardShowsAllParts bool `json:"board_shows_all_parts,omitempty"`
	// NoClearPartials turns off a dedicated loader's Clear partials: its
	// board never asks a driver to pull a home's full so that a buffer partial
	// goes home, and Core refuses the home clear. False, also what a Core
	// predating this field sends, is the clear every loader has.
	NoClearPartials bool `json:"no_clear_partials,omitempty"`
	// EdgeStationUID is the station uid of the Edge that works this loader
	// (bin_loaders.edge_station_uid): that Edge makes the loader's screen and
	// keeps its windows on it, and every other Edge takes nothing of it. Blank,
	// also what a Core predating this field sends, picks no Edge: each Edge
	// infers from the screens it already has.
	EdgeStationUID string `json:"edge_station_uid,omitempty"`
	// EdgeDisplayName is that Edge's display name as Core holds it, so an Edge
	// can name another on its page. Display only; never compared.
	EdgeDisplayName string `json:"edge_display_name,omitempty"`
	// Positions are the loader's member homes: its windows (shared_window) or
	// its dedicated positions.
	Positions []LoaderPosition `json:"positions,omitempty"`
	// Payloads is the shared allowed set, on a shared_window loader only.
	Payloads []LoaderPayloadInfo `json:"payloads,omitempty"`
}

// LoaderPosition is one home of a loader. For a dedicated_positions loader it is
// a position node bound to exactly one payload; for a shared_window loader it is
// one window of the shared cluster, carrying no per-position payload (the shared
// set rides LoaderInfo.Payloads). Which of the two a position is comes from the
// parent loader's Layout, the one discriminator.
type LoaderPosition struct {
	// CoreNodeName is the position's (or window's) node NAME, the Edge's key
	// space.
	CoreNodeName string `json:"core_node_name"`
	// PayloadCode is the payload a dedicated position is bound to; empty for a
	// window, a buffer, or a position not yet assigned one (HomeKind tells the
	// last two apart).
	PayloadCode string `json:"payload_code"`
	// HomeKind tells apart the two things a blank PayloadCode can mean on a
	// dedicated loader: a kept-partial buffer slot, and a home the operator
	// dragged in but has not assigned a payload yet. It is Core's
	// bin_loader_homes.home_kind, which Home.InSourcePool reads to keep an
	// unassigned home out of the loader's source pool while a buffer stays in.
	// Additive, with no sentinel: an older Core sends nothing, every position
	// decodes "", and the reader falls back to the empty-payload inference
	// (LoaderHomeKindHome, LoaderHomeKindBuffer).
	HomeKind string `json:"home_kind,omitempty"`
	// The loader's UOP threshold is not on this wire: it is Core's alone (the
	// threshold monitor orders from it, Core's pages report a missing one). An
	// older Core still sending uop_threshold is ignored on decode.

	// Ordinal is where the operator put this window: the order an admin
	// screen lets them drag a loader's windows into, persisted by Core. It
	// decides which window a carrier goes to, since the funnel case delivers
	// to "the first window" and spreading fills free windows in order.
	//
	// Additive, with no sentinel: an older Core sends nothing, every position
	// decodes 0, every comparison ties, and the reader falls through to its
	// name ordering. The rule both sides share is in shared/windoworder.
	Ordinal int `json:"ordinal,omitempty"`
}

// LoaderHomeKind values for LoaderPosition.HomeKind, mirroring Core's
// bin_loader_homes.home_kind. A home is a payload-pinned position (or one
// waiting for its payload); a buffer holds kept partials and pins nothing.
// Empty is an older Core, and the reader classifies by empty payload; a blank
// is not read as a home, since an older Core sends blank for buffers too.
const (
	LoaderHomeKindHome   = "home"
	LoaderHomeKindBuffer = "buffer"
)

// Loader layouts and replenishment modes. They cross the wire, so Core and
// the Edge spell them from these literals rather than each its own (the
// third loader family, produce/consume, is ClaimRole in types.go). Each side
// keeps its local names derived from them: Core's loaders.LayoutSharedWindow
// is an untyped constant, the Edge's domain.LayoutSharedWindow a LoaderLayout.
const (
	// LoaderLayoutSharedWindow: load points draw on one shared budget.
	LoaderLayoutSharedWindow = "shared_window"
	// LoaderLayoutDedicatedPositions: each position is bound to its own cell.
	LoaderLayoutDedicatedPositions = "dedicated_positions"
)

const (
	// LoaderReplenishmentOperator: the operator stages and clears at the board.
	LoaderReplenishmentOperator = "operator"
	// LoaderReplenishmentThreshold: UOP threshold replenishment.
	LoaderReplenishmentThreshold = "threshold"
)

// LoaderPayloadInfo is one entry in a shared_window loader's allowed payload set.
type LoaderPayloadInfo struct {
	PayloadCode string `json:"payload_code"` // one payload of the allowed set
}

// --- Production data schemas ---

// EdgeStale is sent by core to notify an edge that it has been marked stale.
// It goes to the stale station alone (the envelope's Address.Station), so the
// body does not name it; an older Core also sent a "station_id", which no
// Edge read.
type EdgeStale struct {
	Message string `json:"message"` // a human-readable detail
}

// EdgeRegisterRequest is sent by core to ask an edge to re-register. It is
// addressed by the envelope's Address.Station (one station, or every Edge for
// the dashboard's re-sync), so the body does not name it; an older Core also
// sent a "station_id", which no Edge read.
type EdgeRegisterRequest struct {
	Reason string `json:"reason"` // why it should
}

// --- Payload Catalog ---

// CatalogPayloadsRequest is sent by edge to request the payload catalog.
type CatalogPayloadsRequest struct{}

// CatalogPayloadInfo describes a single payload template in the catalog.
type CatalogPayloadInfo struct {
	ID          int64  `json:"id"`           // Core's payload id
	Name        string `json:"name"`         // the payload template's name
	Code        string `json:"code"`         // the unique payload code
	Description string `json:"description"`  // a human-readable description
	UOPCapacity int    `json:"uop_capacity"` // the standard pack, in the bin's count: parts for a part alone, kits for a kit
	// CATID is the payload's part identity from its Core manifest: the
	// DISTINCT part numbers, comma-joined (a single-part payload sends one
	// value; a multi-part kit sends the full list). The edge splits it back
	// into the style's part-identity SET — membership semantics, so a
	// multi-part payload contributes every part it carries rather than
	// nothing. Empty when the payload's manifest carries no part numbers.
	CATID string `json:"catid,omitempty"`
	// Manifest is the payload's manifest template: its lines in Core's order
	// (payload_manifest by id), each a part and its per-cycle ratio. The Edge's
	// load modal reads it from its catalog copy instead of asking Core per tap.
	// Absent when the payload has no lines, so a row without a template
	// encodes, and digests, as a row from an older Core does.
	// PIN: TestCatalogDigest_ManifestLines
	Manifest []ManifestItem `json:"manifest,omitempty"`
}

// CatalogPayloadsResponse carries the core's payload catalog.
type CatalogPayloadsResponse struct {
	// Payloads is Core's payload catalog.
	Payloads []CatalogPayloadInfo `json:"payloads"`
	// Digest is the FeedCatalog digest of Payloads (CatalogDigest). Absent from
	// an older Core.
	Digest string `json:"digest,omitempty"`
}

// OrderStatusRequest asks Core for the current authoritative status of a set of orders.
type OrderStatusRequest struct {
	OrderUUIDs []string `json:"order_uuids"`
}

// OrderProjection is the Core → Edge push of a whole order row
// (SubjectOrderProjected), so an order Core authored has a row on the Edge
// and shows on the operator board. Core re-sends it freely (on creation, and
// for anything the reconcile finds missing), so the Edge upserts by uuid: a
// duplicate is a no-op. It carries no process_node_id, an Edge-local key the
// Edge resolves from DeliveryNode (null when no process node matches, a
// supported shape), and no station_id (the receiving Edge is the station).
// Additive: an older Edge that does not register the subject logs and drops
// it. PIN: TestReconcile_HealingIsIdempotent
type OrderProjection struct {
	OrderUUID    string    `json:"order_uuid"`
	OrderType    OrderType `json:"order_type"`
	Status       string    `json:"status"`
	Quantity     int64     `json:"quantity,omitempty"`
	SourceNode   string    `json:"source_node,omitempty"`
	DeliveryNode string    `json:"delivery_node,omitempty"`
	PayloadCode  string    `json:"payload_code,omitempty"`
	PayloadDesc  string    `json:"payload_desc,omitempty"`
	// RetrieveEmpty distinguishes a pull of an empty carrier from a pull of a
	// full one. Carried explicitly rather than derived from OrderType, because
	// the Edge column is separate and the two have drifted before.
	RetrieveEmpty bool `json:"retrieve_empty,omitempty"`
	// OriginID / OriginClass are the demand-episode attribution, passed through
	// so a projected row answers "why does this exist" the same way a locally
	// created one does.
	OriginID    string `json:"origin_id,omitempty"`
	OriginClass string `json:"origin_class,omitempty"`
	// QueueReason / QueueCode mirror OrderStatusSnapshot's, so a projection that
	// arrives for a queued order explains the wait without a second round trip.
	QueueReason string `json:"queue_reason,omitempty"`
	QueueCode   string `json:"queue_code,omitempty"`
	// Version is the row's orders.version, as on OrderUpdate: a projection
	// that lands after a newer status was applied is older, and the station
	// keeps what it has. 0 is an older Core.
	Version int64 `json:"version,omitempty"`
	// No fault fields: OrderUpdate and OrderStatusSnapshot carry them. A
	// projection is dispatch.ProjectionFor, a pure mapping from the orders
	// row, and the fault clock is derived from order_history. The gap closes
	// itself: a projection heals an order the Edge has never heard of, and the
	// next reconcile names it, so it arrives as an OrderStatusSnapshot with
	// the clock. integration/scenarios/order_projection_drift_test.go refuses
	// a field here that nothing populates and nothing stores.
}

// OrderStatusSnapshot is the current Core-side view of an order. It carries no
// station, source node, delivery node or vendor order id: an older Core sent
// all four and no Edge read them (the Edge holds its own row).
type OrderStatusSnapshot struct {
	OrderUUID   string `json:"order_uuid"`
	Found       bool   `json:"found"`
	Status      string `json:"status,omitempty"`
	ErrorDetail string `json:"error_detail,omitempty"`
	// QueueReason is Core's current blocking signal for a queued order
	// (orders.queue_reason) — e.g. "no bin of requested payload in node
	// group AMR Supermarket". Re-evaluated by the dispatcher/scanner and
	// cleared on dispatch, so Edge refreshes it on each status resync.
	QueueReason string `json:"queue_reason,omitempty"`
	// QueueCode is the structured category behind QueueReason
	// (protocol.QueueCode). Carried on the snapshot (additive) so an Edge
	// resync doesn't lose the code; old Edge ignores it.
	QueueCode string `json:"queue_code,omitempty"`
	// Fault fields mirror OrderUpdate's, so a boot reconcile restores a faulted
	// order's clock instead of leaving the board with a badge and no sentence
	// until the next push — which, for an order that is already stuck, may
	// never come. Same semantics: set only while faulted, cleared by the Edge
	// from the status. See OrderUpdate for why they are not QueueReason.
	FaultSince        *time.Time `json:"fault_since,omitempty"`
	FaultDeadline     *time.Time `json:"fault_deadline,omitempty"`
	FaultNoticeAfterS int        `json:"fault_notice_after_s,omitempty"`
	FaultRef          *TermRef   `json:"fault_ref,omitempty"`
	// Version is the row's orders.version, as on OrderUpdate: the reconcile
	// applies a snapshot only when it is newer than what the station last
	// applied. 0 is an older Core.
	Version int64 `json:"version,omitempty"`
}

// OrderStatusResponse carries the authoritative Core-side state for requested orders.
type OrderStatusResponse struct {
	Orders []OrderStatusSnapshot `json:"orders"`
	// Unlisted carries orders for the asking station that the Edge did NOT name
	// — Core-authored ones it has no row for. This is the healing half of the
	// reconcile, and it is why the reconcile is load-bearing rather than a
	// backstop: the Core → Edge outbox drops a message permanently once it is
	// past its retry limit, so a lost projection is a normal event and the only
	// thing that repairs it is the Edge finding out here.
	//
	// Additive: an older Edge decodes the snapshots and ignores this field, which
	// leaves it exactly where it is today.
	Unlisted []OrderProjection `json:"unlisted,omitempty"`
}

// NodeStructureChanged is sent Core→Edge when a node group's structure changes
// (reparent or group deletion). Edge uses this to refresh its node cache, and
// logs the node's name and the action. An older Core also sent the node's id
// and its old and new parent ids, which no Edge read.
type NodeStructureChanged struct {
	NodeName string `json:"node_name"`
	Action   string `json:"action"` // "reparented" or "group_deleted"
}

// Inventory delta envelopes: the count changes the Edge sends, on TypeData
// subjects routed to Core's CoreDataService. Order is kept per scope by
// Core's inventory_delta_dedup, keyed (station, scope_kind, scope_key, epoch)
// with last_seq as a high-water mark (apart from inbox dedup, which gates
// order processing): SequenceID grows per scope on the Edge, and Core skips
// a message at or below last_seq. A skip is not a loss when the message
// carries Net, the scope's running total: Core applies Net minus what it has
// applied for the scope, so what a skipped, reordered or requeued message
// carried lands with the next one applied (uop.InventoryDeltaService).

// BinUOPDeltaReason names the cause of a count change to a bin, as the old
// stream's bin delta carried it. Core's audit rows and its copy of each
// station's log store these strings (store/stationlog Change.Reason), so a
// rename should come with a migration. A cycle count, an operator load and a
// partial sent back at release are not deltas: they write the count directly.
type BinUOPDeltaReason string

const (
	// ReasonConsumeTick: a PLC consume tick drained the bin past the active
	// lineside pile (or with none). A negative delta.
	ReasonConsumeTick BinUOPDeltaReason = "consume_tick"
	// ReasonProduceTick: a PLC produce tick filled the bin. A positive delta.
	ReasonProduceTick BinUOPDeltaReason = "produce_tick"
	// ReasonABFallthrough: an A/B-cycling consume tick charged to the inactive
	// node's bin. A negative delta.
	ReasonABFallthrough BinUOPDeltaReason = "ab_fallthrough"
	// ReasonCaptureReduction: the operator pulled parts to lineside on
	// release; a negative delta, the sum of the captures.
	ReasonCaptureReduction BinUOPDeltaReason = "capture_reduction"
	// ReasonOperatorCorrection: an operator correction sent as a delta. No
	// Edge sends it.
	ReasonOperatorCorrection BinUOPDeltaReason = "operator_correction"
)

// LinesideBucketState is a lineside pile's state, on the Edge and in Core's
// mirror alike.
type LinesideBucketState string

const (
	// LinesideBucketActive — parts the operator pulled from a bin to the bench.
	// Ticks drain it before the bin, and Core counts it as on-hand, from the
	// pull until the node's cutover.
	LinesideBucketActive LinesideBucketState = "active"
	// LinesideBucketStranded — what was left of an active pile at a cutover
	// (every active-style flip on the process): a record of a count anomaly,
	// since operators run out what they pull and a leftover is most likely a
	// declaration error. It does not drain, count on either side, or revive.
	LinesideBucketStranded LinesideBucketState = "stranded"
)

// LinesideBucketLevel is one lineside pile row as the Edge holds it after a
// change, on SubjectLinesideBucketLevel: the level, not the change. The Edge
// is the pile's only writer and Core's copy a mirror: Core sets its
// (CoreNodeName, PayloadCode, State) row to Qty, 0 meaning the row is gone,
// so the next level heals a lost or reordered one, and the Edge re-sends
// every row at boot. Qty sums every Edge process node with that CoreNodeName.
// Drained is the consume drains in the flush window, for Core's drain ledger
// (a pull or a strand is not consumption). SequenceID orders a row's levels:
// Core applies one above the row's high water, or a lower one with a later
// WindowEnd (a restored Edge), and re-anchors.
type LinesideBucketLevel struct {
	CoreNodeName string              `json:"core_node_name"`
	PayloadCode  string              `json:"payload_code"`
	State        LinesideBucketState `json:"state"`
	Qty          int                 `json:"qty"`
	Drained      int                 `json:"drained"`
	SequenceID   int64               `json:"sequence_id"`
	WindowEnd    time.Time           `json:"window_end"`
}

// UOPAdjustment carries an absolute UOP value Core has set for a carrier: a
// count (the bins page's, or one taken at the line), a load, a clear, or a
// lifecycle reset (BinManifestService's epoch bump). The Edge writes it to
// process_node_runtime_states.remaining_uop_cached and emits EventUOPAdjusted,
// which refreshes the operator screen. A count's copy to the station whose log
// it was declared at names that row (LogEra, LogID); any other carries its
// station's stream fence (AsOfNet); a placement (Released) carries neither. It
// carries no time: no Edge release reads one, and an older Core's adjusted_at
// key is dropped by the decoder. CoreNodeName names the target process node.
type UOPAdjustment struct {
	BinID        int64  `json:"bin_id"`
	CoreNodeName string `json:"core_node_name"`
	NewRemaining int    `json:"new_remaining"`
	Actor        string `json:"actor"`
	// Released means the bin left CoreNodeName in Core by a hand move, a
	// retire, or a ghost eviction under another carrier's arrival: the Edge
	// clears that node's active_bin_id, so its ticks stop charging a bin that
	// has left, and ignores NewRemaining. An older Edge ignores the field.
	Released bool `json:"released,omitempty"`
	// PlacedSeq is set only with Released: a placement stamp (a
	// bin_placement_seq value) drawn in the transaction that moved the bin off.
	// Every landing the move ends was stamped before it and a later return
	// after, so the Edge refuses a Released when the seat's placed_seq is
	// greater: that seat holds a landing the move did not end
	// (processes.LeaveSeat). Absent or 0 is an older Core, and the
	// Edge clears a seat that still holds the bin; an older Edge ignores it.
	// PIN: TestHandleUOPAdjustment_ALateReleasedDoesNotClearTheCarrierLandedAgain
	PlacedSeq int64 `json:"placed_seq,omitempty"`
	// Epoch carries the bin's delta_epoch. Set on a plain count correction
	// (record_count): when the correction lands on a staged-but-unbound bin,
	// Edge binds it with this epoch, so the resumed delta stream carries the
	// bin's current generation, as Core's epoch-aware dedup needs. Zero on the
	// Released path and from older Cores.
	Epoch int64 `json:"epoch,omitempty"`
	// AsOfNet and AsOfSeq are Core's applied_net and last_seq for
	// (AsOfStation, BinID, Epoch), read in the transaction that wrote
	// NewRemaining. An Edge below the floor holding BinID at Epoch rebases:
	//
	//   remaining = NewRemaining + (flushed_net - AsOfNet) + unflushed
	//
	// ignoring an AsOfSeq below the last it took for the (bin, epoch). A
	// current Edge writes the count as stated, the fence telling only a
	// current Core's lifecycle copy from an older one's. Set on every copy
	// naming no row (net 0 at seq 0 with no cursor, as after a reset); nil on
	// the row's copy, a cursor with no net, a placement, and an older Core's.
	// PIN: TestAnnouncement_EveryCountMadeAtCoreNamesItsDeclarationsRow
	// PIN: TestCount_ACountWithNoRowIsWrittenAsStated
	AsOfNet *int64 `json:"as_of_net,omitempty"`
	AsOfSeq *int64 `json:"as_of_seq,omitempty"`
	// AsOfStation is the station whose stream AsOfNet measures: the copy's own
	// addressee. Any other station modelling the node takes NewRemaining as is.
	AsOfStation string `json:"as_of_station,omitempty"`
	// LogEra and LogID name the row of the addressee's station log the count
	// was declared at: the declaration's own anchor (Core's appendDeclaration,
	// the Edge's row a count names, else the row Core had applied; behind a
	// correction as of a later row, the row Core has applied, NewRemaining the
	// bin's count as of it), set only in the copy to the anchor's station; zero
	// for none. The station applies the count at that row, rebased by the parts
	// its seat's own rows after it moved the cart by, unless a later row set the
	// cart's count (the Edge's countAtRow), as it applies the line count's
	// reply. Additive: an older Edge ignores them.
	// PIN: TestHandleUOPAdjustment_ACountAtItsRowIsRebasedByTheRowsAfterIt
	// PIN: TestPeerWire_AnAddedKeyIsTodaysAndThePeersIgnoreIt
	LogEra int64 `json:"log_era,omitempty"`
	LogID  int64 `json:"log_id,omitempty"`
	// PayloadCode and PayloadKnown name what the carrier holds after a reset a
	// person declared (an admin Load Payload or Clear, a non-lifecycle Actor):
	// the part, or a known-empty carrier for a clear. The station records it as
	// the carrier standing at the node, so the counts it sends carry the part
	// the carrier now holds. PayloadKnown is false on every other adjustment: a
	// count does not assert identity, and a lifecycle reset's carrier is named
	// by its own landing or departure. Older Edges ignore the fields.
	PayloadCode  string `json:"payload_code,omitempty"`
	PayloadKnown bool   `json:"payload_known,omitempty"`
}

// BinEpochRefresh is the body of a SubjectBinEpochRefresh message: the
// carrier at CoreNodeName has started a new generation, and Epoch is it. It
// carries no count because nobody declared one: Core puts it in a door's
// refusal of a count taken under an ended generation, which shows the Edge is
// behind and says nothing about the parts in the carrier. The Edge writes the
// stamp and reports its next counts under it. The Edge ignores a refresh
// naming a carrier it does not hold at that node. Core sends no
// SubjectBinEpochRefresh message since its delta applier was deleted.
// PIN: TestBinCountDoor_Arms
type BinEpochRefresh struct {
	BinID        int64  `json:"bin_id"`
	CoreNodeName string `json:"core_node_name"`
	Epoch        int64  `json:"epoch"`
}

// PlantClaimsReport is the body of a SubjectPlantClaims data message
// (Edge → Core): the full claim set for one process, every style it can run
// and, per style, the (node, payload) assignments the sourceability reads.
// The Edge owns the plant spec; Core mirrors it, so a recompute does not need
// the Edge up, replacing ProcessID's mirror on every message less what names a
// node another station holds (one node, one station: NodeInfo.RefusedHolder).
// A lost report is healed by Digest on the heartbeat (the full snapshot runs
// only while Core does not speak feeds). Loaders and unloaders are not claims
// (no manual_swap claim); their seats are in Positions, for addressing.
// Additive: an older Core ignores new fields.
type PlantClaimsReport struct {
	// ProcessID is the Edge plant-spec process identifier (the process's
	// Name on Edge — e.g. "SNF2"). Core mirrors it verbatim as the cache
	// key; it is the logical partition for the sourceability computation.
	ProcessID string `json:"process_id"`
	// Styles is the full set of styles this process can run, each with its
	// claim list. A style with no sourceability-relevant claims still
	// appears (empty Claims) so Core knows the style exists for an
	// all-styles recompute.
	Styles []PlantClaimsStyle `json:"styles"`
	// ConfigGen is a stale-report guard Core honours but no Edge sets: the
	// publisher leaves it zero, and zero always applies. Core would skip a
	// report whose ConfigGen is older than the one its mirror holds for the
	// process; with every report at zero that never happens, and a lost or
	// out-of-order report is healed by Digest instead. Kept on the wire so a
	// sender that does stamp it is still understood.
	ConfigGen int64 `json:"config_gen,omitempty"`
	// Digest is ClaimsDigest of this report, set by the Edge where it builds
	// it. Core stores it per station and process and quotes it on the heartbeat
	// ack to the station that sent it, so a lost or out-of-order report is
	// noticed and re-sent. Absent from an older Edge.
	Digest string `json:"digest,omitempty"`
	// Positions are the core node names, sorted and de-duplicated, where this
	// process binds carriers that no claim in Styles names: its loader windows
	// and homes and its FG drains (a Core-owned loader has no claim row on the
	// Edge). Core mirrors them so the landing's address read finds this station
	// at those seats. omitempty: a process with none encodes, and digests,
	// exactly as before the field existed, so no Edge republishes on upgrade
	// for nothing; the digest carries the field, so a change re-sends it.
	Positions []string `json:"positions,omitempty"`
}

// PlantClaimsStyle is one style of a process in a PlantClaimsReport.
type PlantClaimsStyle struct {
	// StyleID is the Edge plant-spec style identifier (the style's Name on
	// Edge within ProcessID). Together (ProcessID, StyleID) is the
	// sourceability computation key.
	StyleID string `json:"style_id"`
	// Claims is the set of sourceability-relevant node claims for this
	// style. Manual_swap (loader/unloader) claims are excluded at the
	// publisher; only the material-flow claims the netting reads appear.
	Claims []PlantClaim `json:"claims"`
	// Active marks the style the process is currently running — Edge's
	// processes.active_style_id, the field the Edge resolves node claims
	// through. At most one style per process carries it.
	//
	// Additive: an older Core simply never sets its mirror column, and the
	// sourcing page keeps saying no style is marked running. Absent on a
	// report from an older Edge, which is indistinguishable from "this
	// process has no active style set" — both mean Core must not claim to
	// know what is running.
	Active bool `json:"active,omitempty"`
}

// PlantClaim is one (node, payload) assignment under a style: an Edge
// NodeClaim reduced to what Core answers without the Edge. The fields up to
// ReorderPoint are what the netting reads to say whether a style can run; the
// three legs after them (InboundSource, OutboundDestination, PairedCoreNode)
// answer the demand loop's question, where parts come from and go, and ride
// here because they are replaced wholesale with the rest of the claim. The
// sourceability verdict does not read the legs. The rest of a NodeClaim
// (staging positions, the per-claim flags, reorder-point provenance,
// auto-request) stays on the Edge: a field crosses when Core has a reader.
type PlantClaim struct {
	// CoreNodeName is the node the claim binds (Core's node-name key
	// space). The netting nets bin/order/reservation state against this.
	CoreNodeName string `json:"core_node_name"`
	// Role is the material-flow direction: "consume" (node pulls material
	// from upstream) or "produce" (node pushes material downstream).
	Role ClaimRole `json:"role"`
	// SwapMode is the changeover/dispatch mode for the claim. Carried so
	// the computation can distinguish the flow modes; manual_swap never
	// appears (excluded at the publisher).
	SwapMode SwapMode `json:"swap_mode"`
	// PayloadCode is the binding payload for non-manual_swap claims. For a
	// single-payload claim this is the value the netting matches against.
	PayloadCode string `json:"payload_code"`
	// ContainmentDestination is where a contained payload's bins divert
	// instead of the claim's ordinary FG outbound destination (quality
	// containment). Blank = unconfigured = the divert is inert for this
	// claim. Core resolves the divert at dispatch against its own
	// authoritative containment state; this field only names WHERE.
	ContainmentDestination string `json:"containment_destination,omitempty"`
	// PartialDestination is where the claim's carrier goes when it leaves the
	// line unfinished: its part set, its count above 0 and below capacity (a
	// node or a group). Blank = it goes where a full goes. Core judges
	// "unfinished" from its own count and chooses the drop; this field only
	// names WHERE.
	PartialDestination string `json:"partial_destination,omitempty"`
	// AllowedPayloadCodes is the effective payload set this claim accepts
	// (the Edge's NodeClaim.AllowedPayloads). For most claims this is just
	// [PayloadCode]; carried as the canonical set the netting reads.
	AllowedPayloadCodes []string `json:"allowed_payload_codes"`
	// UOPCapacity is the bin capacity (UOP) for the claim's payload — the
	// denominator context for time-to-empty. Read by the at-risk tier.
	UOPCapacity int `json:"uop_capacity"`
	// ReorderPoint is the role-dependent replenishment trigger, and BOTH
	// roles read it as a UOP count: a consume cell asks for material at it on
	// the way down; a produce cell asks for its empty at it on the way up when
	// it is strictly between zero and UOPCapacity, at capacity otherwise.
	// protocol.ClaimDemandLevel is the one spelling of that rule, called by
	// the Edge's trigger (domain.NodeClaim.DemandLevel) and by Core's
	// inventory loop, which reads this mirrored value from style_claims.
	ReorderPoint int `json:"reorder_point"`

	// The claim's legs: three node names besides CoreNodeName, the arcs of
	// the material loop through this cell, which Core's loop compiler reads to
	// know this node pulls from that pool and returns to the other. All three
	// are omitempty: the feed is one message per process on every spec edit
	// (and a periodic snapshot while Core does not speak feeds), and most claims
	// configure no leg. Blank means not reported, the same as from an Edge
	// that predates the fields, and Core's answer to both is that it does not
	// know the claim's legs and should not invent them.

	// InboundSource is the pool this claim's inbound material is picked up
	// FROM — a node name or a group name; Core resolves either. Blank means
	// not reported.
	InboundSource string `json:"inbound_source,omitempty"`
	// OutboundDestination is where this claim's outbound material is dropped
	// off TO — a node name or a group name, the same resolution as
	// InboundSource. Blank means not reported.
	OutboundDestination string `json:"outbound_destination,omitempty"`
	// PairedCoreNode is the claim's partner position, and it carries TWO
	// meanings depending on SwapMode — the partner side at a sequential
	// (A/B) cell, the back press at a press-index cell. Mirrored verbatim
	// rather than disambiguated here: the overload lives on Edge's
	// NodeClaim (see its field comment and docs/terminology.md), and a
	// mirror that renamed it per mode would be a second vocabulary for the
	// same column. Blank means not reported.
	PairedCoreNode string `json:"paired_core_node,omitempty"`
}

// SourcingStateReport is the Core → Edge sourceability feed (SubjectSourcingState).
// It carries the verdict for one or more (process, style) pairs. Snapshot marks a
// full replace (every style Core knows, so Edge can drop stale rows); a change
// delta (Snapshot=false) carries only the styles whose verdict just changed.
// Value schema is ADDITIVE-only — an older Edge ignores unknown fields, and one
// that does not register the subject logs-and-drops the whole message.
type SourcingStateReport struct {
	// States are the per-(process, style) verdicts.
	States []SourcingState `json:"states"`
	// Snapshot true is a full replace of the edge's slice (the edge drops rows
	// not in it); false or absent is a change delta of only the styles whose
	// verdict moved.
	Snapshot bool `json:"snapshot,omitempty"`
}

// SourcingState is one (process, style)'s sourceability verdict on the wire.
// Status is the GATED result: when the owner has not enabled the at-risk tier a
// yellow-computed style arrives here as "green" with AtRisk empty, so no screen
// ever shows an unvalidated yellow.
type SourcingState struct {
	// ProcessID is the process key, plant.claims' process_id.
	ProcessID string `json:"process_id"`
	// StyleID is the style key within the process.
	StyleID string `json:"style_id"`
	// Status is "green", "yellow", "red", or "not_configured".
	//
	// "not_configured" means the style has no sourceability claims, so there is
	// no verdict — NOT that it is fine. It is never selectable. An older Edge
	// that does not know the value must treat it as not-selectable rather than
	// falling back to a capable state; the picker's default arm does that.
	Status string `json:"status"`
	// Missing lists the payloads no available bin could satisfy (RED only).
	Missing []string `json:"missing,omitempty"`
	// Absent lists the Missing payloads Core has no bin of at all: none free,
	// none spoken for, none riding a robot (RED only; a subset of Missing). It
	// is the only "dry" an Edge may refuse a REQUEST on, because it is the only
	// one with nothing to wait for; a payload in Missing and not here is
	// congestion. An older Core never sends it, which reads as nothing absent,
	// the safe side.
	Absent []string `json:"absent,omitempty"`
	// AtRisk lists lines projecting empty within the horizon (yellow tier only).
	AtRisk []SourcingAtRisk `json:"at_risk,omitempty"`
	// Reason is the operator-facing generated sentence (Core owns the wording;
	// the HMI displays it verbatim and never invents text).
	Reason string `json:"reason,omitempty"`
	// ComputedAt is when Core computed the verdict.
	ComputedAt time.Time `json:"computed_at"`
}

// SourcingAtRisk is one line's time-to-empty projection on the wire.
type SourcingAtRisk struct {
	PayloadCode        string  `json:"payload_code"`          // the payload projecting empty
	Node               string  `json:"node,omitempty"`        // the line (node) the projection is for
	TimeToEmptySeconds float64 `json:"time_to_empty_seconds"` // projected seconds until the line empties (lower fills first)
}

// DemandOriginState is the whole episode row, sent on every change: state
// transfer, not events, because a copy rebuilt by replaying opened/closed
// events can diverge from the one the Edge holds. Core upserts on origin_id,
// guarded by Revision:
//
//	duplicate delivery   same revision, a no-op.
//	out-of-order arrival the older message loses the comparison.
//	lost message         the next state change carries current truth.
//	the last message     is enough on its own: lose all but the close and
//	                     Core still converges.
//
// PIN: TestUpsertDemandOrigin_RevisionGuard
type DemandOriginState struct {
	OriginID string `json:"origin_id"`
	// Revision is monotonic per origin, stamped by the Edge on every change,
	// and it alone decides whether an arriving message is newer than what
	// Core holds: not a timestamp, which two services cannot agree on.
	Revision int64 `json:"revision"`
	// EpisodeKey is the computed identity. Core keys its partial unique index
	// on it, so both services build it with the constructors in episode_key.go
	// rather than formatting their own.
	EpisodeKey string `json:"episode_key"`
	Kind       string `json:"kind"`
	// Direction carries the cell's ROLE — produce or consume, the claim's own
	// two values (ClaimRole). The JSON key is `direction`; its values are a
	// role, never "supply"/"evacuate" (see protocol/episode_key.go).
	Direction ClaimRole `json:"direction,omitempty"`
	Trigger   string    `json:"trigger,omitempty"`
	// TriggerRef is the claim key or ProcessChangeoverID behind the mint —
	// forensic, not identity.
	TriggerRef string `json:"trigger_ref,omitempty"`
	// ProcessID is the grain of a cell episode (choreography spans nodes, the
	// process does not): the Edge process name ("SNF2"), not its SQLite row
	// id, the same identity as process_styles.process_id and
	// PlantClaimsReport.ProcessID, so Core joins the three (CellEpisodeKey).
	// PIN: TestProcessIdentityHasOneTypeAcrossEveryWire
	ProcessID string `json:"process_id,omitempty"`
	// CoreNodeName is the head node. Forensic, not the key.
	CoreNodeName string    `json:"core_node_name,omitempty"`
	PayloadCode  string    `json:"payload_code,omitempty"`
	OpenedAt     time.Time `json:"opened_at"`
	// OpenedTotal is the reading at the falling edge — the number the decision
	// was made from, whatever its quality.
	OpenedTotal int `json:"opened_total"`
	Threshold   int `json:"threshold"`
	// ExpectedOrders is the system's own stated intent, stamped once at the
	// falling edge and not recomputed or accumulated per re-fire. For a cell
	// episode it is the orders its swap makes (Engine.sendSwap), not the 1 bin
	// RequestNodeMaterial is asked for. Nullable on purpose: the threshold
	// kind divides by the catalog's UOPCapacity, and Core's sizing
	// (dispatch.BinsToReachThreshold) refuses a capacity at or below 0, so an
	// unknowable denominator is nil, shown as "—", never a 0 or 1 that would
	// read as a real ratio.
	ExpectedOrders *int `json:"expected_orders,omitempty"`
	// ExpectedUnknownReason says WHY the denominator is unknowable, when it is.
	// A NULL with no reason is indistinguishable from a bug.
	ExpectedUnknownReason string `json:"expected_unknown_reason,omitempty"`
	// RerequestCount is operator pushes that JOINED this episode.
	RerequestCount int `json:"rerequest_count,omitempty"`
	// Discretionary marks an operator request with no open episode on a node
	// the system reads as fine. Either the ledger is wrong, or the reorder
	// point is, or the operator knows something the count does not. FLAG, DO
	// NOT CONCLUDE.
	Discretionary bool `json:"discretionary,omitempty"`
	// ClosedAt is nil while the episode is open. Its presence IS the close —
	// there is no separate close message to lose.
	ClosedAt *time.Time `json:"closed_at,omitempty"`
	// CloseReason is one of the CloseReason* constants. Empty while open.
	CloseReason string `json:"close_reason,omitempty"`
	// ClosedBy is "notification" or "sweep" — WHICH MECHANISM ended the
	// episode. Empty means the sender did not say, which is a different fact
	// from "a notification path closed it": an older Edge sends nothing here.
	// It exists because the reconciling sweep uses the same close_reason codes
	// as the notification paths deliberately, so without this a total silent
	// failure of every notification path is indistinguishable from health.
	ClosedBy string `json:"closed_by,omitempty"`
}

// Episode close reasons.
const (
	// CloseReasonRecovered — the level came back above its threshold plus the
	// hysteresis margin. The ordinary ending.
	CloseReasonRecovered = "recovered"
	// CloseReasonChangeoverComplete / CloseReasonCancelled — the changeover
	// kind's two endings.
	CloseReasonChangeoverComplete = "changeover_complete"
	CloseReasonCancelled          = "cancelled"
	// CloseReasonThresholdChanged — the denominator moved, so the episode ends
	// and a new one opens. Continuing would make cost_ratio a division by a
	// number that was never in force.
	CloseReasonThresholdChanged = "threshold_changed"
	// CloseReasonThresholdRemoved — the binding went away underneath it.
	CloseReasonThresholdRemoved = "threshold_removed"
	// CloseReasonClaimRemoved — the cell-side mirror of threshold_removed: the
	// claim that was below its level is gone, or the process swapped to a
	// style that does not claim that payload there. The need did not recover;
	// it stopped being asked. The demand reconciler finds it by sweeping
	// (closed_by=sweep), since nothing fires when a claim quietly stops
	// existing; a process delete and a node retire send it as
	// closed_by=notification.
	CloseReasonClaimRemoved = "claim_removed"
	// CloseReasonUnattributed — a childless episode aged out: no order was
	// ever attributed to it and nothing called it off. Core's demand
	// reconciler closes it by sweep, provisionally (the owner's own close
	// replaces it), since an alarm that never clears reads as a broken one.
	CloseReasonUnattributed = "unattributed"
)

// Which mechanism ended an episode: values for DemandOriginState.ClosedBy and
// demand_origins.closed_by. The sweep uses the same close_reason codes as the
// notification paths on purpose, so this is what shows which machinery does
// the work, and a silent failure of every notification path is visible.
const (
	ClosedByNotification = "notification"
	ClosedBySweep        = "sweep"
)

// ─── Supply refusal ──────────────────────────────────────────────────────

// Supply refusal actions, SupplyRefusalState.Action's values: what happened
// to a refusal. Each action writes a disjoint set of fields, which lets a row
// with two authors on two edges (the loader opens it, the cell answers it)
// merge without a revision counter or a last-writer-wins race.
const (
	// SupplyRefusalOpened — the loader operator said they cannot fill the call.
	SupplyRefusalOpened = "opened"
	// SupplyRefusalAcked — the cell answered: wait, or change over.
	SupplyRefusalAcked = "acked"
	// SupplyRefusalClosed — the refusal ended. A LOAD at that window (the normal
	// path, the parts arrived) or UNDO (the mis-tap path). Both delete.
	SupplyRefusalClosed = "closed"
)

// Supply refusal choices, SupplyRefusalState.AckChoice's values: the cell
// operator's answer.
const (
	// SupplyRefusalChoiceWait — "I know, and I am holding for this part." The
	// window stays open, the order stays queued, nothing is cancelled.
	SupplyRefusalChoiceWait = "wait"
	// SupplyRefusalChoiceChangeover — the demand is abandoned; the cell is going
	// a different direction. Routes through StartProcessChangeover, which cancels
	// the pre-dispatch orders as a general property.
	SupplyRefusalChoiceChangeover = "changeover"
)

// SupplyRefusalState is one refusal, keyed on the CARD the loader operator is
// standing at: (LoaderNode, PayloadCode). Both board layouts reduce to that
// pair — a shared window renders one card per payload, a dedicated home one card
// per position — so the key needs no layout branch anywhere it travels.
//
// Sent Edge → Core on SubjectSupplyRefusal, and Core → every edge on
// SubjectSupplyRefusalState. The receiving edge filters locally: show it to a
// cell that has an outstanding call for that part, which is the same predicate
// the supplier's endpoint enforces before accepting the refusal.
type SupplyRefusalState struct {
	// Action is one of SupplyRefusalOpened / Acked / Closed and decides which of
	// the fields below are authoritative in this message.
	Action string `json:"action"`

	LoaderNode  string `json:"loader_node"`
	PayloadCode string `json:"payload_code"`

	// Opened fields.
	RefusedAt time.Time `json:"refused_at,omitempty"`
	// RefusedBy is STATION-level. The loader board carries no operator identity,
	// so this is the station name and not a person — named honestly rather than
	// dressed up as attribution it cannot make.
	RefusedBy string `json:"refused_by,omitempty"`

	// Acked fields.
	AckAt     *time.Time `json:"ack_at,omitempty"`
	AckChoice string     `json:"ack_choice,omitempty"`
	// AckProcessID is the process NAME ("SNF2") of the cell that ANSWERED,
	// matching the demand grain. Note it is who answered, not who was told —
	// with a broadcast there is no single addressee to record.
	AckProcessID string `json:"ack_process_id,omitempty"`
}

// SupplyRefusalSnapshot is Core's open refusal set, sent to one Edge on
// SubjectSupplyRefusalSnapshot when that Edge's FeedRefusals digest differs from
// Core's. Open carries every refusal Core holds open, each with Action
// SupplyRefusalOpened and its ack fields filled where answered. The Edge does
// not simply replace its table with it: a refusal has two authors, and an
// Edge keeps (and re-sends) the facts it authored that Core has not recorded
// (the Edge's ApplySupplyRefusalSnapshot). It carries no digest: the Edge
// digests its own table after applying it (RefusalsDigest), which its next
// heartbeat quotes. An older Core also sent a "digest", which no Edge read.
type SupplyRefusalSnapshot struct {
	Open []SupplyRefusalState `json:"open"`
}

// --- Containment: Core -> Edge ---

// PayloadContainmentRow is one payload's containment flag as the screens read
// it. The row persists after deactivation so the alert's history survives it.
// Core's domain.PayloadContainmentRow is an alias of this type, so Core's rows
// and the containment feed's cannot drift apart.
type PayloadContainmentRow struct {
	PayloadCode   string     `json:"payload_code"`
	Active        bool       `json:"active"`
	Reason        string     `json:"reason"`
	ActivatedBy   string     `json:"activated_by"`
	ActivatedAt   *time.Time `json:"activated_at"`
	DeactivatedBy string     `json:"deactivated_by"`
	DeactivatedAt *time.Time `json:"deactivated_at"`
}

// HeldBinRow is one bin carrying the quality-hold marker. Its location is the
// node name only: the screens render the name, and the Edge has no Core node id
// to read.
type HeldBinRow struct {
	BinID       int64      `json:"bin_id"`
	Label       string     `json:"label"`
	PayloadCode string     `json:"payload_code"`
	NodeName    string     `json:"node_name"`
	HoldBy      string     `json:"hold_by"`
	HoldAt      *time.Time `json:"hold_at"`
	// Epoch is the load the bin holds (bins.delta_epoch), which an UNHOLD names
	// (QualityHoldRequest). Absent from an older Core.
	Epoch int64 `json:"epoch,omitempty"`
}

// ContainmentDestination is one node a containment claim sends contained bins
// to, with what sits there: its non-group children (a group destination is
// filled through its children) and the occupied bins at it or at any child.
type ContainmentDestination struct {
	Node     string           `json:"node"`
	Children []string         `json:"children"`
	Bins     []ContainmentBin `json:"bins"`
}

// ContainmentBin is one occupied bin at a containment destination or one of its
// children.
type ContainmentBin struct {
	Node        string `json:"node"`
	BinID       int64  `json:"bin_id"`
	Label       string `json:"label"`
	PayloadCode string `json:"payload_code"`
	UOP         int    `json:"uop"`
	// Epoch is the load the bin holds (bins.delta_epoch), and HoldAt when its
	// quality hold was put on, nil while it is not held: what a VERIFY GOOD names
	// (OrderRequest.Epoch, HoldAt). Epoch is absent from an older Core.
	Epoch  int64      `json:"epoch,omitempty"`
	HoldAt *time.Time `json:"hold_at,omitempty"`
}

// ContainmentSnapshot is Core's whole containment state, sent on
// SubjectContainmentSnapshot: broadcast after a known containment write, and to
// one Edge whose FeedContainment digest differs from Core's. Digest is
// ContainmentDigest of the other three fields, computed over the value sent.
type ContainmentSnapshot struct {
	Digest       string                   `json:"digest,omitempty"`
	Flags        []PayloadContainmentRow  `json:"flags"`
	HeldBins     []HeldBinRow             `json:"held_bins"`
	Destinations []ContainmentDestination `json:"destinations"`
}
