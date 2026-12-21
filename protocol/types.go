package protocol

import (
	"slices"
	"time"
)

// Message type constants for the unified protocol.
const (
	// Generic data channel
	TypeData = "data"

	// Edge -> Core (published on orders topic)
	TypeOrderRequest  = "order.request"
	TypeOrderCancel   = "order.cancel"
	TypeOrderReceipt  = "order.receipt"
	TypeOrderRedirect = "order.redirect"

	// Edge -> Core: complex order lifecycle
	TypeComplexOrderRequest = "order.complex_request"
	TypeOrderRelease        = "order.release"

	// Edge -> Core: origination
	TypeOrderIngest = "order.ingest"

	// Core -> Edge (published on dispatch topic)
	TypeOrderAck       = "order.ack"
	TypeOrderWaybill   = "order.waybill"
	TypeOrderUpdate    = "order.update"
	TypeOrderDelivered = "order.delivered"
	TypeOrderError     = "order.error"
	TypeOrderCancelled = "order.cancelled"
	TypeOrderStaged    = "order.staged"
	TypeOrderSkipped   = "order.skipped"
)

// Data channel subject constants.
const (
	SubjectEdgeRegister     = "edge.register"
	SubjectEdgeRegistered   = "edge.registered"
	SubjectEdgeHeartbeat    = "edge.heartbeat"
	SubjectEdgeHeartbeatAck = "edge.heartbeat_ack"

	SubjectEdgeStale           = "edge.stale"
	SubjectEdgeRegisterRequest = "edge.register_request"

	SubjectNodeListRequest  = "node.list_request"
	SubjectNodeListResponse = "node.list_response"

	SubjectCatalogPayloadsRequest  = "catalog.payloads_request"
	SubjectCatalogPayloadsResponse = "catalog.payloads_response"

	SubjectOrderStatusRequest  = "order.status_request"
	SubjectOrderStatusResponse = "order.status_response"

	SubjectNodeStructureChanged = "node.structure_changed"

	// UOP-threshold replenishment has no subject: Core compares combined
	// inventory (bins and piles) per payload with the threshold in
	// demand_registry and creates the retrieve orders itself, so the Edge
	// sizes no replenishment ask. The Edge's replenishment writers are the
	// operator request, the operator push and the unloader auto-push.
	// Scar: protocol-replenishment-one-counter

	// SubjectLinesideBucketLevel — Edge → Core, a pile row's level
	// (LinesideBucketLevel), routed by CoreDataService's SubjectRouter. Dedup
	// is per message, in inventory_delta_dedup keyed (station, scope_kind,
	// scope_key). Deploy Core first: an older Core keeps its delta-fed piles
	// frozen inside its thresholds. A cart's count moves on the station's log
	// (SubjectLogPage), which replaced the bin delta and the tick feed.
	SubjectLinesideBucketLevel = "inventory.lineside_bucket_level"

	// SubjectLogPage — Edge → Core, a page of the Edge's stroke log (LogPage),
	// on the shingo.orders topic. The Edge's log table should be the queue: a
	// page published direct, with no outbox row, and a page Core did not apply
	// sent again from the applied row Core names on the heartbeat ack. It
	// carries no expiry (TestNoExpiry_ExactMembership): Core stores a page
	// only at its applied row plus one and keys each row on (station, era,
	// id), so a late or repeated page writes nothing. An older Core has no
	// route for it, and its router logs and drops it.
	SubjectLogPage = "log.page"

	// SubjectDemandOrigin — Edge → Core, the demand episodes the Edge owns
	// (the cell and changeover kinds) as whole state (DemandOriginState), one
	// subject rather than an opened/closed pair. It is its own subject because
	// a zero-order episode cannot ride an order message, and a cell that asked
	// for hours and got nothing is the row that matters most. It rides the
	// durable outbox, so an episode survives a Core that is down; an older
	// Core logs and drops it. The Edge closes an episode by enqueuing the
	// closing state, then deleting demand_origins_open's row, keeping the row
	// when the enqueue fails: the ordering is the guarantee, not a transaction.
	// PIN: TestOriginState_CloseIsEnqueuedBeforeTheRowGoes
	// PIN: TestCloseEpisode_KeepsRowWhenEnqueueFails
	SubjectDemandOrigin = "demand.origin"

	// SubjectSupplyRefusal — Edge → Core: a loader operator's statement that
	// they cannot fill a standing call, and the cell's answer to it
	// (SupplyRefusalState). It is not an inventory fact: a person on a reach
	// truck can see material, and its absence, that no query here knows about,
	// so it travels as its own message from the person who made it. Three
	// actions on one subject: the row has two authors on different edges, and
	// each action writes its own fields, so neither clobbers the other.
	SubjectSupplyRefusal = "supply.refusal"

	// SubjectPlantClaims — Edge → Core: the plant-spec claim set the
	// sourceability computation reads (PlantClaimsReport), one process per
	// message, on every style or claim edit and on boot or reconnect, and a
	// periodic full snapshot while Core does not speak feeds. Core mirrors it
	// into process_styles/style_claims. Loaders and unloaders are left out at
	// the publisher: they enter the computation through the loader aggregate.
	// Additive; an older Core logs and drops the subject.
	SubjectPlantClaims = "plant.claims"

	// SubjectBinPickedUp — Core → Edge: a robot lifted a bin (BinPickedUp).
	// A released bin left at the line keeps the cell's ticks until the lift;
	// on it the Edge flushes that bin's accumulator and clears the seat's
	// active bin.
	SubjectBinPickedUp   = "transit.bin_picked_up"
	SubjectUOPAdjustment = "inventory.uop_adjustment" // Core -> Edge

	// SubjectBinLanded — Core → Edge: a carrier came to rest at a node a
	// station binds at (BinLanded), the pickup's partner. Core writes it as an
	// outbox row in the transaction that moves the bin, addressed to the
	// claiming station, not broadcast, and it neither expires nor dead-letters
	// (MustArriveTable). It is the Edge's one door for binding a carrier Core
	// placed; order.delivered binds nothing. Every Edge at the floor
	// registers it.
	SubjectBinLanded = "transit.bin_landed" // Core -> Edge

	// SubjectBinReturn — Core → Edge: what happened to a bin a cancelled or
	// failed order left on a robot's deck or short of its last drop
	// (returning, returned, or held for an engineer). NOTICE-ONLY: the order
	// is already terminal at the Edge, and this changes no order status and no
	// lineside count. Sent to that order's station; an Edge too old to
	// register the subject logs and drops it (SubjectRouter unknown-subject
	// path).
	SubjectBinReturn = "transit.bin_return"

	// SubjectBinEpochRefresh — Core → Edge: the carrier you hold has started a
	// new generation; adopt the stamp (BinEpochRefresh). It is not a UOP
	// adjustment: UOPAdjustment.NewRemaining is a plain int with no absent
	// value, so an epoch-only adjustment would carry zero, and the Edge writes
	// the count it is given, zeroing its own count (the one the operator's
	// screen shows) at every carrier repaired. A subject rather than a flag on
	// the adjustment keeps mixed versions safe: an Edge that does not know the
	// subject drops it, where one that did not know a flag would write the zero.
	SubjectBinEpochRefresh = "inventory.bin_epoch_refresh" // Core -> Edge

	// SubjectSourcingState — Core → Edge: the plant-wide sourceability verdict
	// per (process, style), what each process can change over to now
	// (SourcingStateReport). The answer to plant.claims: the Edge reports its
	// claims up, Core computes and pushes the verdict down, so a screen knows
	// before an operator presses CHANGE. Core publishes on a verdict change and
	// a periodic full snapshot; the Edge persists it to SQLite. Additive; an
	// older Edge logs and drops the subject.
	SubjectSourcingState = "sourcing.state"

	// SubjectOrderProjected — Core → Edge: a whole order row
	// (OrderProjection), so an order Core authored appears on the Edge's board.
	// Additive; an older Edge logs and drops it. The push is not the only path:
	// the Core → Edge outbox drops a message for good once it exhausts its
	// retries, so a lost projection is a normal event, and the order status
	// reconcile carries the same shape back (OrderStatusResponse.Unlisted).
	SubjectOrderProjected = "order.projected"

	// SubjectSupplyRefusalState — Core → Edge, broadcast: the current state of
	// every open supply refusal. Routing it would need Core to know which edges
	// host cells short of the payload (inbound_source may name a node group);
	// instead every edge filters to "a cell here has an outstanding call for
	// that part", the predicate the loader's endpoint enforces before it
	// accepts the refusal. sourcing.state is broadcast and filtered the same way.
	SubjectSupplyRefusalState = "supply.refusal_state"

	// SubjectSupplyRefusalSnapshot — Core → one Edge: Core's whole open refusal
	// set, sent when that Edge's heartbeat quotes a FeedRefusals digest that
	// differs from Core's. It is how a lost, expired, reordered or never-sent
	// refusal message heals. Payload: SupplyRefusalSnapshot.
	SubjectSupplyRefusalSnapshot = "supply.refusal_snapshot"

	// SubjectContainmentSnapshot — Core → Edge: the containment state
	// (flags, held bins, what sits at each containment destination), so the
	// Edge's containment screens read a local copy instead of calling Core.
	// Broadcast after a known containment write; unicast to an Edge whose
	// FeedContainment digest differs. Payload: ContainmentSnapshot.
	SubjectContainmentSnapshot = "containment.snapshot"

	// SubjectBinsWatch — Edge → Core: the Core node names this Edge's
	// operator stations draw (BinWatchList). Core keeps the latest list per
	// Edge in memory, quotes its digest on every heartbeat ack
	// (EdgeHeartbeatAck.Owned, OwnedBinWatch), and answers each list with that Edge's
	// node-bins snapshot. Sent on the direct path: a lost list is healed by the
	// next ack, which still quotes the old digest.
	SubjectBinsWatch = "bins.watch"

	// SubjectEdgeCells — Edge → Core: this Edge's whole cell catalog
	// (CellCatalog). Core applies it as authoritative, so an empty catalog
	// empties the station's cells, which EdgeRegister.Catalog cannot do. The
	// Edge should send it on a reporting-point or process-counter save and
	// when the ack's OwnedCells answer differs from its quote, only to a Core
	// whose ack answers OwnedCells (an older Core logs and drops it), and not
	// through a register, whose handling re-runs the claims publish and loader
	// sweeps. The ack heals a lost copy, so it has a plain data TTL.
	SubjectEdgeCells = "edge.cells"

	// SubjectBinsSnapshot — Core → one Edge: the bins at the nodes that Edge
	// watches (NodeBinsSnapshot), under feed key FeedBins. Sent on receipt of
	// a watch list, after a change at a watched node, and when the Edge's
	// heartbeat quotes a different FeedBins digest. Never broadcast: each
	// snapshot is one Edge's list.
	SubjectBinsSnapshot = "bins.snapshot"
)

// AllTypes returns every envelope Type of the two durable topics (the
// constants above), for the startup assertion that every Type has a router
// handler registered at boot and for the router agreement test. A new
// envelope type gets its const above and an entry here. The ephemeral topic's
// types are not here: no router dispatches them (EphemeralTypes).
func AllTypes() []string {
	return []string{
		TypeData,
		TypeOrderRequest,
		TypeOrderCancel,
		TypeOrderReceipt,
		TypeOrderRedirect,
		TypeComplexOrderRequest,
		TypeOrderRelease,
		TypeOrderIngest,
		TypeOrderAck,
		TypeOrderWaybill,
		TypeOrderUpdate,
		TypeOrderDelivered,
		TypeOrderError,
		TypeOrderCancelled,
		TypeOrderStaged,
		TypeOrderSkipped,
	}
}

// CoreInboundSubjects returns every Subject Core handles (envelopes
// originated by Edge: requests, lifecycle, claim sync, inventory deltas).
// Used by cmd/shingocore/main.go's boot-time SubjectRouter coverage
// assertion — adding a new Core-handled subject means adding both the
// const above and an entry here, else boot crashes loudly instead of
// dropping the first inbound envelope on the floor.
func CoreInboundSubjects() []string {
	return []string{
		SubjectEdgeRegister,
		SubjectEdgeHeartbeat,
		SubjectNodeListRequest,
		SubjectCatalogPayloadsRequest,
		SubjectOrderStatusRequest,
		SubjectLinesideBucketLevel,
		SubjectLogPage,
		SubjectPlantClaims,
		SubjectLinesideLevelReport,
		SubjectDemandOrigin,
		SubjectSupplyRefusal,
		SubjectBinsWatch,
		SubjectEdgeAsk,
		SubjectEdgeCells,
	}
}

// EdgeInboundSubjects returns every Subject Edge handles (envelopes
// originated by Core: registration acks, node-list/catalog responses,
// bin-picked-up notifications).
// Used by cmd/shingoedge/main.go's boot-time SubjectRouter coverage
// assertion.
//
// Core's and the Edge's inbound subjects are disjoint: a subject carries its
// direction, so a Core subject on the Edge's router would be a wiring bug,
// unlike the envelope types, which both sides register in full (each no-ops
// the types it sends and does not receive).
func EdgeInboundSubjects() []string {
	return []string{
		SubjectEdgeRegistered,
		SubjectEdgeHeartbeatAck,
		SubjectNodeListResponse,
		SubjectCatalogPayloadsResponse,
		SubjectOrderStatusResponse,
		SubjectEdgeRegisterRequest,
		SubjectEdgeStale,
		SubjectNodeStructureChanged,
		SubjectBinPickedUp,
		SubjectBinLanded,
		SubjectBinReturn,
		SubjectUOPAdjustment,
		SubjectBinEpochRefresh,
		SubjectSourcingState,
		SubjectSupplyRefusalState,
		SubjectSupplyRefusalSnapshot,
		SubjectOrderProjected,
		SubjectContainmentSnapshot,
		SubjectBinsSnapshot,
		SubjectEdgeAnswer,
		SubjectLogCorrection,
	}
}

// AllSubjects returns the union of CoreInboundSubjects and
// EdgeInboundSubjects: every Subject that takes part in production dispatch,
// for tests and the docs generator that walk the full set. The boot-time
// coverage assertions use the role-specific lists above.
func AllSubjects() []string {
	core := CoreInboundSubjects()
	edge := EdgeInboundSubjects()
	out := make([]string, 0, len(core)+len(edge))
	out = append(out, core...)
	out = append(out, edge...)
	return out
}

// Roles for Address.Role.
const (
	RoleEdge = "edge"
	RoleCore = "core"
)

// ClaimRole is the typed role a node plays inside a process style claim:
// what kind of material flow happens at this node. Distinct from
// Address.Role (network identity, "edge"/"core") despite sharing the
// English word "role". It crosses between Edge and Core on the plant-claims
// mirror and serialises as a plain string.
type ClaimRole string

const (
	ClaimRoleConsume ClaimRole = "consume" // node consumes a material payload from upstream
	ClaimRoleProduce ClaimRole = "produce" // node produces a material payload for downstream
)

// ClaimDemandLevel is a claim's demand level: the count a consume cell asks at
// on the way down, or a produce cell on the way up. 0 is no level. Consume: the
// reorder point, its zero the opt-out. Produce: the reorder point only when it
// is strictly earlier than full, else the capacity, whose zero (a payload the
// catalog has no capacity for) is no level. The reasoning is on the Edge's
// NodeClaim.DemandLevel; this is the one spelling of the rule, so Core's
// forecast places and the Edge's trigger cannot disagree about a level.
func ClaimDemandLevel(role ClaimRole, reorderPoint, uopCapacity int) int {
	if role != ClaimRoleProduce {
		return reorderPoint
	}
	if reorderPoint > 0 && reorderPoint < uopCapacity {
		return reorderPoint
	}
	return uopCapacity
}

// InventoryDeltaFlushWindow is the Edge's pile-level flush cadence: a pile's
// changes reach the outbox at most this long after the first. Core's Edges
// page also flags an Edge whose clock is further than this from its own
// (www handlers_edges.go), as Core's cycle times read the Edge's stamps.
const InventoryDeltaFlushWindow = 5 * time.Second

// scope_kind values for the inventory-delta dedup partition. They cross the
// wire: the Edge writes scope_kind when it allocates a sequence id, and Core
// dedups on the value it receives, so a rename on one side alone would stop
// deduplication; both sides spell them from here.
const (
	InvDeltaScopeBin = "bin"
	// InvDeltaScopeBucketLevel is the lineside bucket level's scope, keyed
	// "<core_node_name>|<payload_code>|<state>", not the retired "bucket"
	// scope, whose rows the migrations deleted on both sides.
	InvDeltaScopeBucketLevel = "bucket_level"
)

// OrderType is the typed kind of a fulfillment order, shared by the Edge's
// orders.Order.OrderType and Core's dispatch layer; on the wire it is a plain
// string. Core plans Retrieve, RetrieveEmpty and Move (the plain family) and
// Complex; a TakeHome is issued as a Move; an empty wanted at a height is a
// RetrieveEmpty stating it
// (OrderRequest.Want), not a type of its own. OrderTypeStore and
// OrderTypeIngest name values no production code mints or branches on
// ("store" is the bin resolver's put mode, now binresolver.ResolveMode;
// "ingest" an order a produce ingest once created); deleting them is a
// decision of its own.
type OrderType string

const (
	OrderTypeRetrieve      OrderType = "retrieve"       // pull a loaded bin matching a payload to a destination
	OrderTypeRetrieveEmpty OrderType = "retrieve_empty" // pull an empty bin compatible with a payload to a destination
	OrderTypeStore         OrderType = "store"          // never a kind of order (the bin resolver's put mode); nothing mints it, kept unread
	OrderTypeMove          OrderType = "move"           // generic move; no manifest semantics
	OrderTypeComplex       OrderType = "complex"        // multi-step order composed of sub-steps
	OrderTypeIngest        OrderType = "ingest"         // edge-legacy: no longer minted (manifest-only ingest write); kept for historical order rows
	// OrderTypeTakeHome is a station asking Core to take one bin home: the bin
	// it names (OrderRequest.BinID) standing on its source, to where Core's
	// chooser sends it (shingo-core dispatch.Dispatcher.TakeHome), so the
	// station names no destination. Core issues it as a Move. A keep-staged
	// spot's keeper sends it for a bin that is not the spot's spare. An older
	// Core refuses it as a type it does not serve (TermUnknownType), so Core
	// deploys first.
	OrderTypeTakeHome OrderType = "take_home"
	// OrderTypeReshuffleRestore is the retired restore-blockers housekeeping
	// type: nothing creates one (blockers lie where a dig leaves them), and the
	// constant stays so historical rows and Core's retirement sweep
	// (store/orders.go) match a name rather than a raw string.
	OrderTypeReshuffleRestore OrderType = "reshuffle_restore"
)

// StationBroadcast is the wildcard station value that matches all edge instances.
const StationBroadcast = "*"

// Version is the protocol version every envelope carries (Envelope.Version).
const Version = 1

// validTransitions defines the canonical state machine for order status
// transitions. Core and Edge both use the full set: the Edge stores Core's
// statuses on its row (orders.ApplyCoreStatus), so the operator sees the truth
// of whichever machine owns the order. Every order is born `pending`; its
// hand takes it to `dispatched` in one transaction, or it rests in `queued`
// with the cause on its row. IsTerminal is derived from this table (terminal
// iff no key), so a new non-terminal status needs a key with at least one
// outgoing edge. PIN: TestEveryKeyHasOutgoingEdge
var validTransitions = map[Status][]Status{
	// Pending → Dispatched is the order's hand committing (dispatch.acquireHand):
	// the status is written with the slot, bin and lane claims in one
	// transaction, before the fleet is asked to create, so a lost race commits
	// no robot. Pending → Queued is the park: the hand was not whole, and the
	// cause is on the row first (dispatch's Park refuses a row with none).
	// Pending → Reshuffling is the pivot when the order's source is buried and
	// its dig is planned in its acquire.
	StatusPending: {StatusSubmitted, StatusQueued, StatusDispatched, StatusReshuffling, StatusCancelled, StatusFailed, StatusSkipped},

	// Sourcing is history: nothing enters it, and its key keeps exactly
	// queued's way out, so a row that still says it is not terminal and can
	// move on. PIN: TestTransitions_NothingEntersSourcing
	StatusSourcing: {StatusAcknowledged, StatusDispatched, StatusInTransit, StatusReshuffling, StatusCancelled, StatusFailed, StatusSkipped},

	StatusSubmitted: {StatusAcknowledged, StatusQueued, StatusCancelled, StatusFailed, StatusSkipped},

	// Queued → Dispatched is a parked order's hand, committed before the fleet
	// create as from pending; Acknowledged is reported asynchronously by the
	// vendor later. Queued → Skipped is the end of an order whose work is gone
	// (a complex reserve with no bin at any pickup, a move whose named bin has
	// left). Queued → Reshuffling is a parked order whose source is buried
	// getting its dig.
	StatusQueued: {StatusAcknowledged, StatusDispatched, StatusInTransit, StatusReshuffling, StatusCancelled, StatusFailed, StatusSkipped},

	// Acknowledged|Dispatched → Staged is a robot already standing on its wait
	// node: the fleet finishes the Wait block within a poll and reports
	// CREATED -> WAITING with no RUNNING between.
	// PIN: TestTransitions_ARobotAlreadyOnItsWaitNodeStages
	StatusAcknowledged: {StatusDispatched, StatusInTransit, StatusStaged, StatusCancelled, StatusFaulted, StatusFailed},
	// `dispatched` is the fleet's yes, so nothing leads back from it to a wait:
	// a fleet refusal leaves the order in the status it rests in (pending parks
	// queued), because the order never left it while Core asked.
	StatusDispatched: {StatusInTransit, StatusStaged, StatusDelivered, StatusCancelled, StatusFaulted, StatusFailed},

	StatusInTransit: {StatusDelivered, StatusStaged, StatusCancelled, StatusFaulted, StatusFailed},
	StatusStaged:    {StatusInTransit, StatusDelivered, StatusCancelled, StatusFaulted, StatusFailed},

	// Faulted is the non-terminal grace-period status entered when the fleet
	// reports a transient failure (RDS FAILED). Orders stay faulted until
	// either the fleet recovers (faulted→in_transit), the operator manually
	// finishes (faulted→delivered), or the grace period expires and Core
	// gives up (faulted→failed) or the operator cancels (faulted→cancelled).
	StatusFaulted:   {StatusInTransit, StatusDelivered, StatusFailed, StatusCancelled},
	StatusDelivered: {StatusConfirmed, StatusCancelled, StatusFailed},
	// Reshuffling → Pending is a parent going back to the ladder's start: a
	// complex parent whose dig finished (ResumeCompound), or a parent whose dig
	// was dissolved. Neither is waiting on anything, so neither says `queued`;
	// the parent gets its one acquire at once and lands on `dispatched`, or on
	// `queued` with the cause its park writes. A simple-retrieve compound ends
	// at Confirmed (dispatch AdvanceCompoundOrder).
	StatusReshuffling: {StatusConfirmed, StatusPending, StatusCancelled, StatusFailed},
}

// IsTerminal returns true if the status has no outgoing transitions in
// validTransitions (it is not a key in the map).
func IsTerminal(status Status) bool {
	_, hasOutgoing := validTransitions[status]
	return !hasOutgoing
}

// TerminalStatuses returns every terminal status, sorted: those that appear as
// a transition target but have no outgoing edges of their own, derived from
// validTransitions so a new terminal status joins it. Persistence uses it to
// say "only if this row is still live" in SQL (store.TerminalizeOrder)
// without spelling the set in a query.
func TerminalStatuses() []Status {
	seen := map[Status]bool{}
	for _, allowed := range validTransitions {
		for _, to := range allowed {
			if IsTerminal(to) {
				seen[to] = true
			}
		}
	}
	out := make([]Status, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

// IsValidTransition returns true if transitioning from -> to is a valid state change.
// A terminal `from` (no key in validTransitions) returns false via the lookup miss.
func IsValidTransition(from, to Status) bool {
	allowed, ok := validTransitions[from]
	if !ok {
		return false
	}
	return slices.Contains(allowed, to)
}

// IsForwardJump reports whether `to` is reachable from `from` by some path
// through validTransitions but is not a single legal step: a mirror that
// missed a message. Core owns order state and the Edge reflects it, so when
// the Edge hears only the last of several steps (pending → dispatched →
// staged), the jump is a legal destination Core has already passed through,
// and the Edge's mirror takes it rather than stranding at a status Core left.
// An unreachable jump (a terminal resurrected, a status Core could not reach)
// stays refused. Reachability is the table walked, not a second ordering; a
// terminal `from` reaches nothing.
// PIN: TestMirrorFollowsCore_ForwardJumpLandsAndAlarms
func IsForwardJump(from, to Status) bool {
	if from == to || IsValidTransition(from, to) {
		return false
	}
	seen := map[Status]bool{from: true}
	queue := []Status{from}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range validTransitions[cur] {
			if next == to {
				return true
			}
			if !seen[next] {
				seen[next] = true
				queue = append(queue, next)
			}
		}
	}
	return false
}

// AllValidTransitions returns a copy of the validTransitions map for test
// use. Returns a copy to prevent test mutation of the canonical table.
func AllValidTransitions() map[Status][]Status {
	out := make(map[Status][]Status, len(validTransitions))
	for from, allowed := range validTransitions {
		out[from] = append([]Status(nil), allowed...)
	}
	return out
}
