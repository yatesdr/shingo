// Package dispatch is Core's order engine: it takes an order from its sender
// (an Edge's request, a Core page or keeper), plans it through the planner
// (dispatch/plan), admits it, takes hard what it holds at dispatch (its Hand:
// lanes, slots, bins), asks the fleet for the job (fleet.Backend) and moves
// its status through LifecycleService, Core's order state machine. Lane
// gates, digs and reshuffles, clears and the queue's releasers live here too.
// The design is on docs/order-builder-dispatch.md, docs/order-lifecycle.md,
// docs/lanes.md and docs/queue-releasers.md.
package dispatch

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"shingocore/dispatch/plan"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"shingo/protocol"
	"shingo/protocol/lockcheck"
	"shingo/shared/planttime"
	"shingocore/domain"
	"shingocore/fleet"
	"shingocore/internal/lockorder"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
)

type Dispatcher struct {
	db          *store.DB
	backend     fleet.Backend
	emitter     Emitter
	resolver    NodeResolver
	laneLock    *LaneLock
	stationID   string
	lifecycle   *LifecycleService
	replies     *ReplySender
	planner     *PlanningService
	binManifest *service.BinManifestService
	allocator   *Allocator
	// finder is the shared source-finding seam (see source_finder.go). Owned
	// here so every sourcing consumer resolves through the SAME instance.
	finder *SourceFinder
	// pure is the planner's destination and leg-shape parts (dispatch/plan),
	// over the same reader and the same picker as finder: it reads and never
	// holds or writes.
	pure     *plan.Planner
	DebugLog func(string, ...any)

	// laneGates serializes lane-gate release passes per lane; gateAppendFails
	// debounces the operator-facing queue code for repeated append failures. Both
	// are in-process and crash-volatile by design — see lane_gate_release.go.
	laneGates       *laneGateSerializer
	gateFailMu      lockcheck.Mutex[lockorder.GateFail]
	gateAppendFails map[int64]int

	// dissolving names the compound parents a dissolve pass is deciding right now,
	// so a second pass on the same parent returns instead of deciding again.
	// In-process and crash-volatile, like laneGates — see dissolveCompound.
	dissolveMu lockcheck.Mutex[lockorder.Dissolve]
	dissolving map[int64]bool

	// summoning names the gate-staged orders whose own dig a lane-gate pass has
	// decided and not yet written. In-process and crash-volatile, like dissolving
	// — see summonOwnDigs.
	summonMu  lockcheck.Mutex[lockorder.Summon]
	summoning map[int64]bool

	// postFindHook is a test-only seam fired by the fulfillment scanner between
	// Find and Claim (the single claim point after the claim-move to the scanner).
	// Nil in production; set via SetPostFindHook for deterministic concurrency tests.
	postFindHook func()
	// compoundWrittenHook is a test-only seam fired by CreateCompoundOrder after
	// the compound's children commit and before the parent is moved into
	// reshuffling: the window a cancel can land in. Nil in production; set via
	// SetCompoundWrittenHook.
	compoundWrittenHook func(parentID int64)
	// dwellChoiceHook is a test-only seam fired by the dig dwell's resolver after
	// it has chosen a destination and before it claims it: the window another
	// chooser can take the slot in. Nil in production; set directly by tests in
	// this package.
	dwellChoiceHook func(legID int64, dest *nodes.Node)

	// floorPassHook is a test-only seam the lane floor fires after it has read
	// the waiting set and before it evaluates: the window an event can release a
	// waiter in, which the floor must not record as its own. Nil in production;
	// set directly by tests in this package.
	floorPassHook func()

	// floorSeen is what the previous lane floor pass left waiting (DECISIONS D27
	// R1): the floor records a release only for a waiter whose same waiting
	// state was already in it. In memory, so +0 statements; a restart forgets
	// it and the first pass after records nothing. See SweepLaneWaiters.
	floorSeenMu lockcheck.Mutex[lockorder.FloorSeen]
	floorSeen   map[floorKey]bool

	// waitLines is what each waiting order's per-pass lines last said (WaitLines).
	waitLines WaitLines

	// loaderLocks is one decision lock per loader (loaderLock), keyed by loader
	// id: ReplenishLoader's read-then-insert. In memory; a lock is made on
	// first use and never removed (one per configured loader).
	loaderLocks sync.Map

	// appending is the waits releasers hold, keyed by order and wait (appendKey):
	// the claim (waitClaim), one releaser per order and wait at a time, from its
	// first read that leads to a choice to its last write. In memory; an entry
	// lives for one releaser's call, and a restart forgets it.
	appending sync.Map

	// preHandHook is a test-only seam fired just before a hand is acquired
	// (commitToFleet → acquireHand), with the order's id. Nil in production; set
	// via SetPreHandHook to put a second dispatcher inside the window deterministically.
	preHandHook func(orderID int64)
	// postBirthHook is a test-only seam the wire door fires between its INSERT and
	// its apply (remaining_uop, the resolved destination), with the born order's
	// id: the window in which a row exists that its door has not finished. Nil in
	// production; set via SetPostBirthHook.
	postBirthHook func(orderID int64)

	// familyKeys is the carrier families that name a binTask key, by family id
	// (carrier_keys.go); nil until the first load.
	familyKeys atomic.Pointer[map[int64]familyKeys]

	// binsRows reads Core's current bins rows for node names, for a refusal
	// to carry (protocol.OrderError.Rows); wired by the engine
	// (SetBinsRowsFunc). Nil reads nothing.
	binsRows func(names ...string) []protocol.NodeBinsRow

	// plantZone is the plant's zone, in which a sentence for a person at the
	// station writes a time (cancelRefusal's); wired by the engine
	// (SetPlantZone) from the zone Core's screens use. Nil writes UTC.
	plantZone *time.Location

	// robotSpot is the spot a robot stands at, wired by the engine
	// (SetRobotSpotReader); nil and no order drives out first (outFirst).
	robotSpot RobotSpotReader

	// acquirer is the fulfillment scanner, wired by the engine (SetAcquirer):
	// the lock a door holds and the one acquire it asks for (door.go).
	acquirer Acquirer

	// The table turn (table_turn.go): the fleet's turner and the robot status
	// reader, wired by the engine (SetTableTurner), nil on a fleet that cannot
	// turn a table; the turn nodes, cached so a node with no angle costs no
	// query; the turns sent per wait, in memory (a restart forgets them, which
	// costs at most three more absolute sends); and the alarm a failed turn
	// raises. Behind turnMu, a leaf. turnPending says a turn may be waiting, so
	// the robot poll's hook returns at once when none is (table_turn_hold.go).
	turnMu      lockcheck.Mutex[lockorder.TableTurns]
	turner      fleet.TableTurner
	robotStatus RobotStatusReader
	turnNodes   map[string]turnNode
	turnSent    map[turnKey]*turnSends
	turnAlarm   func(orderID int64, node, detail string)
	turnPending atomic.Bool
}

func NewDispatcher(db *store.DB, backend fleet.Backend, emitter Emitter, stationID, dispatchTopic string, resolver NodeResolver) *Dispatcher {
	binManifest := service.NewBinManifestService(db, service.EpochAnnounce{
		Topic:       dispatchTopic,
		CoreStation: stationID,
	})
	d := &Dispatcher{
		db:          db,
		backend:     backend,
		emitter:     emitter,
		resolver:    resolver,
		laneLock:    NewLaneLockWithDB(db.DB),
		stationID:   stationID,
		binManifest: binManifest,

		laneGates:       newLaneGateSerializer(),
		gateAppendFails: make(map[int64]int),
		turnSent:        make(map[turnKey]*turnSends),
	}
	d.lifecycle = newLifecycleService(db, backend, emitter, resolver, binManifest, d.dbg)
	// A closure rather than the planner itself, because the planner is built a
	// few lines below this one. It is only ever called while handling a
	// request, long after both exist.
	d.lifecycle.serves = func(t protocol.OrderType) bool { return d.planner.Handles(t) }
	d.replies = newReplySender(db, dispatchTopic, stationID, d.dbg)
	// ONE finder, shared by intake planning, the scanner replay (via the
	// planner), the dispatcher's own step resolution, and the allocator. The
	// seam exists so complex sourcing cannot drift from simple sourcing again;
	// two finder instances would be two seams.
	d.finder = NewSourceFinder(db, resolver, d.dbg)
	d.pure = plan.NewPlanner(db, d.finder.picker, resolver, d.dbg)
	d.pure.SetSlotViews(func(groupID int64, l *nodes.DoorLine) plan.Reader { return db.DoorReads(groupID, l) })
	d.lifecycle.pure = d.pure
	d.planner = newPlanningService(db, resolver, d.finder, d.laneLock, d.dbg, d.createDigCompound)
	d.planner.pure = d.pure
	d.allocator = newAllocator(db, binManifest, d.finder, d.dbg)
	d.allocator.slotReleased = d.wakeLanesOfSlots
	d.allocator.takeGroupRoom = d.takeGroupRoomByRank
	d.allocator.waitSay = func(orderID int64, wait QueueWait, format string, args ...any) {
		d.waitLines.Say(d.DebugLog, orderID, wait, format, args...)
	}
	return d
}

func (d *Dispatcher) dbg(format string, args ...any) {
	if fn := d.DebugLog; fn != nil {
		fn(format, args...)
	}
}

func (d *Dispatcher) RegisterPlanner(orderType protocol.OrderType, handler PlanningHandler) {
	d.planner.Register(orderType, handler)
}

// HandleOrderRequest processes a new order from ShinGo Edge.
func (d *Dispatcher) HandleOrderRequest(env *protocol.Envelope, p *protocol.OrderRequest) {
	d.dbg("order request: station=%s uuid=%s type=%s payload=%s delivery=%s source=%s",
		env.Src.Station, p.OrderUUID, p.OrderType, p.PayloadCode, p.DeliveryNode, p.SourceNode)
	// One unit under the scan lock (door.go): the decision, the birth, the
	// apply and the one acquire. The lock is taken before the decision, so the
	// dropoff gate the door decides with and the claim its acquire takes are
	// under one hold.
	d.door(func() { d.handleOrderRequest(env, p) })
}

// requestHeld reports whether Core already holds the order a request names for
// the station that sent it, and logs the repeat. The inbox row is written after
// the handler (middleware.NewInboxDedup), so a request whose first run a crash
// cut is delivered again and meets the order that run issued; it is answered
// with nothing, since the order's own writes tell its station
// (store/order_tell.go). Another station's order under the uuid goes on to its
// refusal. One read on idx_orders_uuid per request.
// PIN: TestRunTwice_OrderRequest
// PIN: TestRunTwice_ComplexRequest
func (d *Dispatcher) requestHeld(env *protocol.Envelope, orderUUID, what string) bool {
	if orderUUID == "" {
		return false
	}
	o, err := d.db.GetOrderByUUID(orderUUID)
	if err != nil || o == nil || o.ParentOrderID != nil || o.Requester() != env.Src.Station {
		return false
	}
	log.Printf("dispatch: %s %s from %s is order %d, which Core holds (%s): a repeat, nothing done",
		what, orderUUID, env.Src.Station, o.ID, o.Status)
	return true
}

func (d *Dispatcher) handleOrderRequest(env *protocol.Envelope, p *protocol.OrderRequest) {
	if d.requestHeld(env, p.OrderUUID, "order request") {
		return
	}
	if _, refusal := d.takeOrder(env, p, false); refusal != nil {
		d.replies.SendRefusal(env, protocol.OrderError{OrderUUID: p.OrderUUID, ErrorCode: refusal.Code,
			Detail: refusal.Detail, Rows: d.rowsAt(refusal.Touched)})
	}
}

// rowsAt is Core's bins rows for the nodes a refusal is about, none for no nodes.
// They go with the sentence, so the Edge redraws the source from Core's row before
// it shows the refusal.
// PIN: TestNamedBinMove_ABinNotAtTheSourceIsRefusedAtBirth (engine)
func (d *Dispatcher) rowsAt(nodes []string) []protocol.NodeBinsRow {
	if d.binsRows == nil || len(nodes) == 0 {
		return nil
	}
	return d.binsRows(nodes...)
}

// takeOrder issues the plain order p asks for on behalf of env's station and
// asks for its hand once, inside the door. A refusal wrote no row; an order the
// planner cannot serve is issued and failed. One whose planner was stopped by a read
// that failed (failedIn) is issued and waits, unless it is an ask's (asked): an ask's
// door can answer that Core could not, and a person presses again.
// PIN: TestDoors_AFaultIsNeverARefusal, TestOrderMessage_ADropThatCannotBeReadWaits (www)
func (d *Dispatcher) takeOrder(env *protocol.Envelope, p *protocol.OrderRequest, asked bool) (*orders.Order, *lifecycleError) {
	// The planner decides before the row is born, so the pick rides the INSERT
	// (orders.plan) and the scanner does not pick again. The decision is
	// applied to the born row below, as planTransport applied it.
	var decided *transportDecision
	order, payloadCode, lifecycleErr := d.lifecycle.CreateInboundOrder(env.Src.Station, p,
		func(o *orders.Order, payloadCode string, cart *bins.Bin) (plan.Plan, error) {
			if !d.planner.decidesAhead(o.OrderType) {
				return plan.Plan{}, nil
			}
			dec := d.planner.decideTransport(o, payloadCode, cart)
			if err := dec.unread(); asked && err != nil {
				return plan.Plan{}, err
			}
			decided = &dec
			return dec.Plan(), nil
		})
	if lifecycleErr != nil {
		if lifecycleErr.Err != nil {
			d.dbg("create inbound order %s: %v", p.OrderUUID, lifecycleErr.Err)
		}
		return nil, lifecycleErr
	}
	if d.postBirthHook != nil {
		d.postBirthHook(order.ID)
	}

	var result *PlanningResult
	var planErr *planningError
	if decided != nil {
		result, planErr = d.planner.applyTransport(order, env, *decided)
	} else {
		result, planErr = d.planner.Plan(order, env, payloadCode)
	}
	if planErr != nil {
		if planErr.Err != nil {
			d.dbg("plan order %s (%s): %v", p.OrderUUID, p.OrderType, planErr.Err)
		} else {
			d.dbg("plan order %s (%s): %s", p.OrderUUID, p.OrderType, planErr.Detail)
		}
		// Transient contention clears on its own, so the order waits rather than
		// failing — under the cause the planner wrote. One that wrote none is left
		// `pending` for the next pass: a wait with no cause is never written.
		if planErr.Transient() {
			d.dbg("dispatch: %s for order %s — transient contention, waiting", planErr.Code, p.OrderUUID)
			if order.QueueCode != "" {
				d.parkBorn(order)
			}
			return order, nil
		}
		d.failOrder(order, env, planErr.Code, planErr.Detail)
		return order, nil
	}
	if result == nil || result.Handled {
		return order, nil
	}
	if payloadCode != "" && order.PayloadCode == "" {
		if err := d.db.UpdateOrderPayloadCode(order.ID, payloadCode); err != nil {
			d.dbg("update payload code order %d: %v", order.ID, err)
		}
		order.PayloadCode = payloadCode
	}
	// The order goes from its birth to its hand. A decision that is already a
	// wait parks with its cause; a buried pick goes to the acquire, which plans
	// the dig from it; a found one is asked for its whole hand once. Either way
	// the scanner is the single claimer, and an order that dispatches now is
	// not told `queued`.
	switch {
	case result.Queued:
		d.parkBorn(order)
	case result.Buried != nil:
		d.acquireBorn(order.ID, &SourceResult{Outcome: OutcomeReshuffle, Buried: result.Buried})
	default:
		d.acquireBorn(order.ID, nil)
	}
	return order, nil
}

// ErrParentGone is a dig refused because the order it was for had already
// ended: the store's refusal (store.ErrParentGone), named here for the scanner.
// The caller stops; it neither fails the order nor parks it.
var ErrParentGone = store.ErrParentGone

// PlanBuriedReshuffle plans and dispatches the reshuffle compound for an order
// whose source resolved buried in the fulfillment scanner: the one place a
// plain order's dig is planned, whether burial is found at the wire door's
// acquire or arises later. The caller must have cleared the dropoff-capacity
// gate: the compound's retrieve is the delivery, and AdvanceCompoundOrder does
// not re-check capacity (Scanner.tryFulfill checks it first, under scanMu).
// PIN: TestTwoHoldersThroughIntakeBuriedArm
// Do not advance the compound after this returns: createCompound already
// dispatched the first child (see planBuriedReshuffle). An ErrReshuffleWait
// error means requeue and retry; anything else fails the order.
func (d *Dispatcher) PlanBuriedReshuffle(order *orders.Order, buried *BuriedError) error {
	if _, pe := d.planner.planBuriedReshuffle(order, buried); pe != nil {
		if pe.Transient() {
			return &ReshuffleWaitError{
				Cause:  reshuffleWaitCause(pe),
				Detail: pe.Detail,
				// The params are attached here, where they are known: the scanner
				// writes this park on top of the planner's and holds neither the
				// lane nor its lock, so the corridor, the excavation and the
				// holder ride the error to keep both writes saying the same thing.
				Params: buriedWaitParams(d.db, d.laneLock, order, buried).withHolder(promisedHolder(pe.Err)),
			}
		}
		return pe
	}
	return nil
}

// ReshuffleWaitError is ErrReshuffleWait plus which congestion it was: a lane
// reserved for someone else's dig, no free shuffle slot, or a blocker bin
// claimed by an order carrying it out. Each has its own releaser, so each
// gets its own cause on the row rather than the blanket reshuffle-congestion.
type ReshuffleWaitError struct {
	Cause  QueueCause
	Detail string
	// Params are the operator-facing facts about THIS wait — the lane, and the
	// dig holding it. Filled at the planner, where they are known; read by
	// ReshuffleWaitParams at the park site, which is in another package.
	Params QueueParams
}

// buriedWaitParams names the corridor and the excavation for a buried-source
// wait. DigOrderID is best-effort and zero is honest: digWaitFor reads the
// lane's excavation owner, and a demand's source hold has none.
func buriedWaitParams(db *store.DB, laneLock *LaneLock, order *orders.Order, buried *BuriedError) QueueParams {
	p := QueueParams{}
	if order != nil {
		p.Payload = order.PayloadCode
	}
	if buried == nil {
		return p
	}
	// The lane's name: BuriedError carries only its id, and the corridor is
	// the most useful fact in the wait. A name that cannot be read still
	// leaves the dig id and the holder: the facts fail independently.
	if n, err := db.GetNode(buried.LaneID); err == nil && n != nil {
		p.Lane = n.Name
	}
	p.DigOrderID = digWaitFor(laneLock, buried.LaneID)
	return buriedIn(db, p)
}

// buriedIn is p, the params of a wait for a cart buried in a lane, with
// CartsInFront set when the lane p.Lane names is its group's only storage
// (laneIsOnlyStorage). Every wait for a buried source that names a lane takes
// its params through it, so the planner's write and the scanner's say the same
// words. A read that fails leaves CartsInFront false: the words are as before.
// PIN: TestOneLaneGroup_ABuriedPullWaitsForTheCartsInFront (engine)
func buriedIn(db *store.DB, p QueueParams) QueueParams {
	if p.Lane == "" {
		return p
	}
	if lane, err := db.GetNodeByName(p.Lane); err == nil && lane != nil {
		p.CartsInFront = laneIsOnlyStorage(db, lane)
	}
	return p
}

func (e *ReshuffleWaitError) Error() string {
	return fmt.Sprintf("%s: %s", ErrReshuffleWait, e.Detail)
}

func (e *ReshuffleWaitError) Unwrap() error { return ErrReshuffleWait }

// ReshuffleWaitCause reads the cause off a wait error for callers outside this
// package. Falls back to the historical blanket tag, so an error that predates
// the typed shape still lands somewhere honest rather than blank.
func ReshuffleWaitCause(err error) QueueCause {
	var rw *ReshuffleWaitError
	if errors.As(err, &rw) && rw.Cause != "" {
		return rw.Cause
	}
	return CauseReshuffleCongestion
}

// ReshuffleWaitParams reads the operator-facing facts off a wait error, for the
// park site outside this package, as its cause renders them (withCartsInFront).
// Falls back to the payload alone, which is what the plain path wrote before
// MG3-1b.
func ReshuffleWaitParams(err error, fallbackPayload string) QueueParams {
	if rw, ok := errors.AsType[*ReshuffleWaitError](err); ok {
		return withCartsInFront(rw.Cause, rw.Params)
	}
	return QueueParams{Payload: fallbackPayload}
}

// reshuffleWaitCause maps a transient planning code onto the cause tag that goes
// on the row. A code with no mapping falls back to the blanket tag rather than
// writing a blank — but adding a transient code and not adding it here is a gap,
// not a default.
func reshuffleWaitCause(pe *planningError) QueueCause {
	switch pe.Code {
	case codeLaneLocked:
		return CauseLaneLocked
	case codeNoShuffleSlot:
		return CauseNoShuffleSlot
	case codeBlockerClaimed:
		// TAKES THE ERROR, NOT JUST THE CODE. One code carries both blocker
		// refusals, so the code alone cannot answer this — see digBlockerCause.
		return digBlockerCause(pe.Err)
	case codeReadFailed:
		return CauseReadFailed
	}
	return CauseReshuffleCongestion
}

// digBlockerCause picks between the two blocker waits, which share a planning
// code and differ in their releaser: a claimed blocker has a robot driving it
// out; a promised one is held by a demand that outranks the dig and has no
// robot yet. The distinction travels on the error, not the code:
// codeBlockerClaimed is protocol.TermBlockerClaimed, a persisted string.
// planBuriedReshuffle parks with this cause and the scanner re-derives it from
// the ReshuffleWaitError, so the two writes agree.
func digBlockerCause(err error) QueueCause {
	var refused *store.BlockerClaimedError
	if errors.As(err, &refused) && refused.Promised {
		return CauseDigBlockerPromised
	}
	return CauseDigBlockerClaimed
}

// promisedHolder is digBlockerCause's other half: who the dig is waiting
// behind, or 0 when this refusal is not the ranked one. Only the promised park
// names a holder; zero renders nothing, the rule DigOrderID follows.
func promisedHolder(err error) int64 {
	var refused *store.BlockerClaimedError
	if errors.As(err, &refused) && refused.Promised {
		return refused.HolderID
	}
	return 0
}

// ErrReshuffleWait reports planning-time congestion rather than a fault: the
// lane is mid-reshuffle for another order (lane_locked), or no shuffle slot is
// free to park the blockers (no_shuffle_slot). Callers wait and retry; demand
// does not terminate for congestion. A sentinel, so callers outside the
// package and their tests can match it with errors.Is and construct it.
// PIN: TestComplexReplay_NoShuffleSlot_WaitsThenReshuffles
var ErrReshuffleWait = errors.New("reshuffle not plannable yet")

// dispatchToFleet sends the order and acks the station that asked, when that
// station has a row for it (a dig's leg is acked to nobody). It returns the
// refusal rather than disposing of it, because its callers dispose
// differently: the redirect has a person waiting and fails the request; a
// compound leg waits, since failing it would fail the parent, which is the
// demand.
// PIN: TestCompound_FleetRefusalParksTheLegAndKeepsTheDemand
func (d *Dispatcher) dispatchToFleet(order *orders.Order, env *protocol.Envelope, sourceNode, destNode *nodes.Node, hand Hand) error {
	// A redirect passes an empty hand (its bins are already held); a compound leg
	// passes its bin (legHand), which it takes at this handover and not at birth.
	if _, err := d.dispatchToFleetCore(order, sourceNode, destNode, hand); err != nil {
		return err
	}
	// A station with no row for the order is acked nothing (Need.StationKnows):
	// a dig's leg, whose envelope is synthetic.
	if !order.StationUnaware {
		d.sendAck(env, order.EdgeUUID, order.ID, sourceNode.Name)
	}
	return nil
}

// payloadForDispatch answers what the robot is asked to carry, for the two
// fleet-facing decisions below: the robot group and the advanced load
// sequence. When the order names no payload the bin does: by now the order
// names its bin (the scanner writes bin_id at claim time; the bin-move door at
// creation), and this is the one place every simple-transport door passes
// through. An empty-intent order is excluded: an empty carrier is generic on
// purpose, and a leftover code would re-tag it and pick the robot. The value
// is written back best-effort, so the row says what moved.
// PIN: TestPayloadForDispatch_ReadsTheBinOnlyForABlankNeed
func (d *Dispatcher) payloadForDispatch(order *orders.Order) string {
	if order.PayloadCode != "" || SourcesEmpty(order.SourceIntent) {
		return order.PayloadCode
	}
	// Read the bin id and the carts fresh: the scanner writes them moments
	// before calling here, after the snapshot in hand. Its one cart, or of
	// several the one its plan leaves at its process node.
	fresh, err := d.db.GetOrder(order.ID)
	if err != nil || fresh == nil {
		return order.PayloadCode
	}
	binID := materialCart(fresh)
	if binID == nil {
		return order.PayloadCode
	}
	bin, err := d.db.GetBin(*binID)
	if err != nil || bin == nil || bin.PayloadCode == "" {
		return order.PayloadCode
	}
	if uerr := d.db.UpdateOrderPayloadCode(order.ID, bin.PayloadCode); uerr != nil {
		d.dbg("dispatch: recording payload %q on order %d failed: %v (dispatching with it anyway)",
			bin.PayloadCode, order.ID, uerr)
	} else {
		order.PayloadCode = bin.PayloadCode
	}
	d.dbg("dispatch: order %d carries %s (read from bin %s) — robot group and load sequence follow it",
		order.ID, bin.PayloadCode, bin.Label)
	return bin.PayloadCode
}

// pinnedVehicleFor returns the robot an order must go to, or "" when the fleet
// is free to choose, which is every order but a carried-bin recovery. It keys
// on the intent, not on robot_id being set: the fleet writes robot_id when it
// assigns a robot, so pinning on it would re-pin every redispatch to the last
// robot.
func pinnedVehicleFor(order *orders.Order) string {
	if order == nil || order.SourceIntent != SourceIntentOnDeck {
		return ""
	}
	return order.RobotID
}

// robotGroupForPayload resolves the SEER robot-dispatch group configured on a
// payload template (→ rds.SetOrderRequest.Group). An empty code, an unknown
// payload, or a lookup error degrades to "" (the vendor's default robot
// assignment): a robot-group lookup should not block material flow. It is the
// fallback for an order with no bin to read; the capability decision is
// robotGroupForOrder (robot_group.go), which reads the bin.
func (d *Dispatcher) robotGroupForPayload(payloadCode string) string {
	if payloadCode == "" {
		return ""
	}
	p, err := d.db.GetPayloadByCode(payloadCode)
	if err != nil || p == nil {
		d.dbg("robot group: payload %q lookup failed (%v) — using vendor default", payloadCode, err)
		return ""
	}
	return p.RobotGroup
}

// loadSequenceForPayload resolves a payload's configured advanced load
// sequence: its ordered binTask names and the one that lifts. nil when the
// payload has none, the payload is unknown, the named sequence is not in the
// registry, or it names no binTask; nil emits today's single JackLoad block.
// A lookup failure degrades to nil: config-time validation and RDS's 50001
// order-issue rejection are the guards, not the dispatch hot path.
func (d *Dispatcher) loadSequenceForPayload(payloadCode string) *payloads.LoadSequence {
	if payloadCode == "" {
		return nil
	}
	p, err := d.db.GetPayloadByCode(payloadCode)
	if err != nil || p == nil || p.AdvancedLoadSequence == "" {
		return nil
	}
	seq, err := d.db.GetLoadSequence(p.AdvancedLoadSequence)
	if err != nil || seq == nil {
		d.dbg("load sequence %q for payload %q not resolvable (%v) — normal load",
			p.AdvancedLoadSequence, payloadCode, err)
		return nil
	}
	if len(seq.TaskNames) == 0 {
		return nil
	}
	return seq
}

// dispatchToFleetCore is the plain path's fleet create: vendor order ID, the
// plan-shaped blocks from buildTransportPlan through orderBlocks, the create
// (CreateOrder, Complete=true for a sealed order), the vendor state, the
// lifecycle transition and the event. dispatchToFleet (the envelope path) and
// DispatchDirect (the UI and scanner path) both call it. It is the one create
// seam for every plain order, so the gated-lane valve branches here: every
// lane-bound plain order ships unsealed whichever caller sent it.
func (d *Dispatcher) dispatchToFleetCore(order *orders.Order, sourceNode, destNode *nodes.Node, hand Hand) (string, error) {
	payloadCode := d.payloadForDispatch(order)

	// A home clear's trade leg ships the plan it was born with,
	// [pickup, wait(vacate), drop]: the create is its lift alone, unsealed,
	// until Core appends the drop on its partner's lift (issueClearTrade). It
	// skips the splice, so the turn rule is asked here.
	if held, ok := heldTradePlan(order); ok {
		turned, tErr := d.spliceTurnWaits(held)
		if tErr != nil {
			return "", tErr
		}
		return d.dispatchHeldTrade(order, turned, sourceNode, payloadCode, hand)
	}

	// Build the plan, then splice it (spliceCoreWaits), the same splice a
	// coordinated plan goes through. A plan that enters a lane is gated, since
	// every lane carries a mark. A destination-deferred dig leg builds
	// [pickup, wait@shallowest-slot] and ships unsealed whatever its lane's
	// mark; a marked lane adds the inbound wait in front of the pickup.
	plan, _, dwelling, err := d.digDwellPlan(order, sourceNode)
	if databaseFault(err) {
		return "", &StatusWriteFailed{OrderID: order.ID, Err: err}
	}
	if err != nil {
		return "", err
	}
	if !dwelling {
		if order.SourceIntent == SourceIntentOnDeck {
			// The bin is already on the pinned robot. See buildUnloadOnlyPlan
			// for why this cannot be a two-step transport plan — and note that
			// a pickup here would also name the SYNTHETIC carrier node, which
			// assertDeclaredEveryLaneItEnters refuses on the wire.
			plan = buildUnloadOnlyPlan(destNode.Name)
		} else {
			plan = buildTransportPlan(sourceNode.Name, destNode.Name, SourcesEmpty(order.SourceIntent))
		}
		// THE PLAN KEEPS THE GROUP ITS DROP WAS CHOSEN FROM (plainGroupDrop),
		// stamped as a complex group drop's step is, so the gate's release asks
		// the group (gatedGroupDrop). Persisted with the spliced plan.
		if hand.DropGroup != "" {
			for i := len(plan) - 1; i >= 0; i-- {
				if plan[i].Action == protocol.ActionDropoff && plan[i].Node == destNode.Name {
					plan[i].Group = hand.DropGroup
					break
				}
			}
		}
	}
	spliced, target, gated, err := d.spliceCoreWaits(d.db, plan, order.ID)
	if databaseFault(err) {
		return "", &StatusWriteFailed{OrderID: order.ID, Err: err}
	}
	if err != nil {
		return "", err
	}
	if !gated && hand.DropGroup != "" {
		// UNREACHABLE: a lane is never without a mark, so a drop into a lane is
		// always gated. Were it not, no release would come to take the paper, so
		// the slot is confirmed here, as any plain storage drop's is.
		hand.Slots = append(hand.Slots, HandSlot{Node: destNode})
		hand.DropGroup = ""
	}
	// A gated order's plan is persisted (buildUnsealedCreate), so its carts'
	// rows are written against it by the walk; so is a plan that gained a turn
	// wait.
	turned := hasTurnWait(spliced)
	if gated || turned {
		if rErr := d.recordCartsForPlan(order, spliced); rErr != nil {
			return "", planNotWritten(order.ID, fmt.Errorf("write the carts of order %d against its spliced plan: %w", order.ID, rErr))
		}
	}
	loadSeq := d.loadSequenceForPayload(payloadCode)
	// The load sequence cannot ride a turn: it expands only the create's
	// pickups, and at a turn node the lift is an append, never expanded. So
	// the order waits, named.
	if turned && loadSeq != nil {
		if node, ok := d.turnLiftWithSequence(spliced); ok {
			d.setQueueReason(order, protocol.QueueWaitingForSlot, CauseTurnLoadSequence,
				QueueParams{TableNode: node, Payload: payloadCode, TableLoadSequence: true})
			return "", fmt.Errorf("order %d: payload %s carries a load sequence and lifts at %s, which turns the table", order.ID, payloadCode, node)
		}
	}
	if gated {
		return d.dispatchGated(order, target, spliced, loadSeq, hand)
	}
	// A PLAN THAT GAINED A TURN WAIT AND NO LANE WAIT goes out unsealed: the
	// create runs to the turn wait, and the table turn appends the rest once
	// the table reads the node's angle (table_turn_hold.go).
	if turned {
		return d.dispatchUnsealed(order, spliced, sourceNode, loadSeq, hand, "turned")
	}

	// A plan an earlier try stored for the spot its bin has since left is not this
	// create's: its wait would read as Core's to release.
	if liftsElsewhere(order, sourceNode.Name) {
		if err := d.DropStoredPlan(order); err != nil {
			return "", err
		}
	}

	vendorOrderID := mintVendorOrderID(order.ID)

	// Expand the load leg into the payload's configured binTask sequence (nil
	// for an unconfigured payload: the single JackLoad block), resolved once
	// above. The carts are read once, for the robot group and the carrier keys.
	carts := d.capabilityBins(order)
	run := createRun(plan, plan, carts)
	run.outFirst = d.outFirst(order, destNode)
	blocks := d.orderBlocks(order, vendorOrderID, run, loadSeq)
	// The order's own priority, and nothing else. Core used to add a depth-derived
	// lane boost here; that was deleted (see lane_gate.go). Lane entries are
	// first-come-first-serve until priority is something the system plans around.
	priority := order.Priority
	req := fleet.CreateOrderRequest{
		OrderID:    vendorOrderID,
		ExternalID: order.EdgeUUID,
		Blocks:     blocks,
		Priority:   priority,
		RobotGroup: d.robotGroupForOrder(order, carts),
		Vehicle:    pinnedVehicleFor(order),
		// The claim's routing hints, if it configured any. Nil/empty is SEER
		// auto-pick, which is every order in the plant until one does.
		KeyRoute: order.KeyRoute,
		KeyTask:  order.KeyTask,
		Complete: true, // no-wait: the fleet completes the order once its blocks finish
	}

	// payload= and robot_group= together name what the job carries and which
	// robots may take it; a blank group is the vendor default. Why the group
	// came out so is logged by robotGroupForOrder, for every path.
	d.dbg("fleet dispatch: order=%d vendor_id=%s from=%s to=%s priority=%d payload=%q robot_group=%q",
		order.ID, vendorOrderID, sourceNode.Name, destNode.Name, priority,
		payloadCode, req.RobotGroup)

	// Record the presence, then claim, commit and name it: commitToFleet
	// (fleet_handover.go) takes occupancy before the handover and releases it
	// on every failure except a lost CAS.
	if err := d.commitToFleet(order, req, "dispatcher", hand, sourceNode, destNode); err != nil {
		return "", err
	}

	d.dbg("order %d dispatched as %s (%s -> %s)", order.ID, vendorOrderID, sourceNode.Name, destNode.Name)
	d.emitter.EmitOrderDispatched(order.ID, vendorOrderID, sourceNode.Name, destNode.Name)
	return vendorOrderID, nil
}

// DemoteAfterFleetRefusal is the one door every fleet refusal of a waiting
// order goes through. A refusal is a blip, so the order is not failed: its hard
// holds go, its paper and its bin pointer stay, and it waits under the
// caller's named cause. The handover closes the ask and demotes the holds in
// one transaction (refuseAsk), so this door writes nothing on an ask still
// open, nothing on a lost CAS, and the cause before `pending → queued` (a
// `queued` row needs one). The scanner's dropoff gate re-runs before the next
// hand, so the first order to re-dispatch claims and the rest park behind it.
// PIN: TestFleetRecovery_TwoDemotedOrdersToOneLineOnlyOneGoes
// PIN: TestDemoteAfterFleetRefusal_OnlyTheFirstRefusalTellsThePark
func (d *Dispatcher) DemoteAfterFleetRefusal(order *orders.Order, refusal error, code protocol.QueueCode, cause QueueCause, params QueueParams) {
	if order == nil {
		return
	}
	if code == "" || cause == "" {
		log.Printf("dispatch: order %d — a fleet refusal with no cause was not demoted: every caller "+
			"that waits names why (F5); a door that does not wait fails the row itself", order.ID)
		return
	}
	if order.AskOpen() {
		log.Printf("dispatch: order %d — the fleet's answer to ask %s was not written, so the order is held "+
			"as asked, with its holds, until a person releases it: %v", order.ID, order.AskedVendorOrderID, refusal)
		return
	}
	d.backToSent(order)
	d.setQueueReason(order, code, cause, params)
	if order.Status == protocol.StatusPending {
		if err := d.lifecycle.Park(order, "dispatcher"); err != nil {
			if IsConcurrentTransition(err) {
				// Another caller owns it now. Nothing of ours to undo.
				log.Printf("dispatch: order %d — fleet refusal lost the CAS: %v (another caller owns "+
					"this order; leaving it alone)", order.ID, err)
				return
			}
			log.Printf("dispatch: order %d could not be parked after a fleet refusal: %v (it rests "+
				"`pending` under its cause, and the next pass asks again)", order.ID, err)
		}
	}
	if askClosed(refusal) {
		return
	}
	// The books, after the status, and only the armor.
	// FAIL CLOSED ON AN UNREADABLE PARENT. This flag gates a DELETE of the order's
	// lane rows, and a leg's rows belong to its parent — so an unanswered question
	// here must mean "keep the lane", not "it must be mine". A kept lane costs the
	// next pass; a wrong release tears the corridor out from under a live dig.
	laneOwner, resolved := d.laneOwnerFor(order.ID)
	if err := d.db.DemoteHoldsAfterFleetRefusal(order.ID, resolved && laneOwner == order.ID); err != nil {
		log.Printf("dispatch: order %d — could not demote its holds after a fleet refusal: %v "+
			"(it keeps armor it has no robot for; the acquiring-claim backstop sweeps it)", order.ID, err)
	}
}

// FleetRefusalCause names the wait a fleet-refused order parks under. It is
// fleet-error ("Robot system not responding — retrying") unless the fleet was
// never asked: a synthetic destination is refused at the commit seam before
// any create, and parks under the cause planning writes for the same fact; or it said
// yes and Core could not write that down (handoverToFleet), which is no answer of
// the fleet's. A fleet that answered (fleet.VendorError) has its words carried onto
// the wait, since "not responding" is false of a system that responded.
func FleetRefusalCause(err error, destination string) (protocol.QueueCode, QueueCause, QueueParams) {
	if errors.Is(err, plan.ErrReadFailed) { // the mark, for a fleet that times out reads as a fault of the connection
		return protocol.QueueFleetUnavailable, CauseReadFailed, QueueParams{}
	}
	if IsSyntheticLocation(err) {
		return protocol.QueueWaitingForSlot, CauseNGRPResolve, QueueParams{Destination: destination}
	}
	return protocol.QueueFleetUnavailable, CauseFleetRefusedCreate, QueueParams{FleetReason: FleetAnswer(err)}
}

// FleetAnswer is the fleet's own refusal in err, rendered for a screen, or ""
// when err carries none (a transport failure: nothing answered).
func FleetAnswer(err error) string {
	var ve fleet.VendorError
	if !errors.As(err, &ve) {
		return ""
	}
	return fleet.FormatVendorError(ve.VendorCode(), ve.VendorText())
}

// DispatchDirect dispatches an order to the fleet without a protocol
// envelope: orders created inside Core and the scanner's after a bin claim
// resolves. The order is `pending` or `queued` and goes to `dispatched` in the
// hand, which takes only the occupancy and the status: the caller's bins are
// already held (a caller that soft-held them uses DispatchHand). Returns the
// vendor order ID.
func (d *Dispatcher) DispatchDirect(order *orders.Order, sourceNode, destNode *nodes.Node) (string, error) {
	// The hand's rule: a plain drop into a lane of a group Core chose is a
	// group drop, whichever door sends it, so its plan keeps the group and the
	// group's pass releases it. It takes nothing here.
	var hand Hand
	if destNode != nil && destNode.Name == order.DeliveryNode {
		storage, lane, err := storageDropoffOf(d.db, destNode)
		if err != nil {
			return "", &StatusWriteFailed{OrderID: order.ID, Err: err}
		}
		if storage && plainGroupDrop(order, lane) {
			hand.DropGroup = lane.ParentName
		}
	}
	return d.dispatchDirect(order, sourceNode, destNode, hand)
}

// DispatchHand dispatches a plain order that SOFT-holds binID (and, for a
// storage dropoff, its destination slot): the slot, the bin, the lane mouths on
// its path, the occupancy and the `dispatched` status are taken in one
// transaction (acquireHand), and the fleet is asked after. It replaces the
// ConfirmForDispatch-then-DispatchDirect pair, whose two confirms committed
// separately and left a slot held when the bin's confirm failed.
//
// A *HandRefusal means nothing is held and the order is where it was (pending,
// or queued): park it under the refusal's Code/Cause — it is a wait, not a fleet
// refusal, and must not go through DemoteAfterFleetRefusal.
func (d *Dispatcher) DispatchHand(order *orders.Order, binID int64, sourceNode, destNode *nodes.Node) (string, error) {
	hand := Hand{Bins: []HandBin{{BinID: binID, RemainingUOP: order.RemainingUOP}}}
	// Only a concrete storage dropoff is hard-claimed; a line or consume point
	// has no slot reservation, and a loader window's row stays pending
	// (holdPosition). A group drop keeps its slot as paper, as a complex group
	// drop does (handFromComplexPlan).
	var (
		storage bool
		lane    *nodes.Node
		err     error
	)
	switch {
	case destNode == nil:
	case destNode.Name != order.DeliveryNode:
		storage, err = isStorageDropoff(d.db, order.DeliveryNode)
	default:
		storage, lane, err = storageDropoffOf(d.db, destNode)
	}
	switch {
	case err != nil:
		return "", &StatusWriteFailed{OrderID: order.ID, Err: err}
	case storage && plainGroupDrop(order, lane):
		hand.DropGroup = lane.ParentName
	case storage:
		hand.Slots = []HandSlot{{Node: destNode}}
	}
	holds, err := d.resolveOrderLaneHolds(sourceNode)
	if err != nil {
		return "", &HandRefusal{OrderID: order.ID, Leg: HandLegLane, Code: protocol.QueueWaitingForMaterial,
			Cause: CauseLaneAcquireError, Err: err}
	}
	hand.Lanes = holds
	return d.dispatchDirect(order, sourceNode, destNode, hand)
}

func (d *Dispatcher) dispatchDirect(order *orders.Order, sourceNode, destNode *nodes.Node, hand Hand) (string, error) {
	// A fleet refusal is returned, not terminalized or undone: the hand has
	// CASed the order to `dispatched`, and the caller moves it (a wait goes
	// through DemoteAfterFleetRefusal; a door with a person fails the row). A
	// refused hand, an ended order, a gone bin (NotAWait) or a lost CAS held
	// nothing and also goes back to the caller.
	return d.dispatchToFleetCore(order, sourceNode, destNode, hand)
}

// checkOwnership verifies the envelope sender owns the order. Core-role
// senders (UI-initiated actions) are allowed. A compound child is not
// station-commandable: ParentOrderID != nil means Core runs it as a step of
// something, and no station may release, cancel, redirect or receipt it, though
// it inherits its parent's station (compound.go) and the reconcile can project
// it to an Edge (CoreDataService.unlistedFor). The requester column keeps its
// audit job; the parent pointer is the discriminator.
// PIN: TestPinDispatch_ChildOrderRefusal
func (d *Dispatcher) checkOwnership(env *protocol.Envelope, order *orders.Order) bool {
	if env.Src.Role == protocol.RoleCore {
		return true
	}
	if order.ParentOrderID != nil {
		return false
	}
	// THE REQUESTER, NOT THE STATION: core-direct's and core-test's pages send as
	// Edges under the actor's name, and own exactly their own orders, as when the
	// actor sat in the station column. Compared with the blank station alone, an
	// envelope with no station would own every actor's order.
	// PIN: TestPinDispatch_OwnershipBySender
	return env.Src.Station == order.Requester()
}

// getOwnedOrder is the sender's order orderUUID, or why there is none, logged:
// sql.ErrNoRows when Core holds no such order for this sender (there is none,
// or it is another's), any other error a read that failed (readFailed), which
// is no answer about the order. A caller answers the two apart.
// PIN: TestPinDispatch_AFailedReadIsNotAnOrderCoreDoesNotHold
func (d *Dispatcher) getOwnedOrder(env *protocol.Envelope, orderUUID string) (*orders.Order, error) {
	order, err := d.db.GetOrderByUUID(orderUUID)
	if readFailed(err) {
		log.Printf("dispatch: order %s, asked about by %s, could not be read: %v", orderUUID, env.Src.Station, err)
		return nil, err
	}
	if err != nil {
		d.dbg("order %s not found: %v", orderUUID, err)
		return nil, err
	}
	if !d.checkOwnership(env, order) {
		// Say which rule refused it: a compound child carries its parent's
		// station_id, so "does not own … (owner: <the same station>)" reads as a
		// contradiction for one.
		if order.ParentOrderID != nil && env.Src.Role != protocol.RoleCore {
			d.dbg("station %s cannot act on order %s: it is a leg of compound order %d, which Core runs",
				env.Src.Station, orderUUID, *order.ParentOrderID)
		} else {
			d.dbg("station %s does not own order %s (owner: %s)", env.Src.Station, orderUUID, order.Requester())
		}
		return nil, sql.ErrNoRows
	}
	return order, nil
}

// refusedOrder is the detail of a door's refusal with no order to act on
// (getOwnedOrder's err).
func refusedOrder(err error) string {
	if readFailed(err) {
		return "Core could not read the order"
	}
	return "order not found or access denied"
}

// HandleOrderCancel processes a cancellation request from ShinGo Edge. A
// cancel that asks (OrderCancel.Intent) comes from a station that has not
// ended its row: Core decides it (cancelRefusal) and answers with the terminal
// write's own tell, or one order.error. One that does not ask (an older Edge,
// a raw Kafka Direct envelope) is a decision already applied, which Core
// follows, answer and all. One that Core could not decide or write is not
// answered, and the station asks it again.
// PIN: TestHandleOrderCancel_AskingIsDecidedByWhereTheCartIs, TestRunTwice_Cancel
// PIN: TestHandleOrderCancel_AFailedStatementIsNotAnswered
func (d *Dispatcher) HandleOrderCancel(env *protocol.Envelope, p *protocol.OrderCancel) {
	stationID := env.Src.Station
	d.dbg("cancel request: station=%s uuid=%s reason=%s asks=%t", stationID, p.OrderUUID, p.Reason, p.Intent)

	order, err := d.getOwnedOrder(env, p.OrderUUID)
	if readFailed(err) {
		// not_found would end the station's row with the robot still working the
		// order. Unanswered, the station asks its cancel again.
		return
	}
	if err != nil {
		d.replies.SendError(env, p.OrderUUID, "not_found", refusedOrder(err))
		return
	}
	// Coded by who decided it: an Edge door is a person's (operator_cancelled,
	// unnamed); the Edge's idle rule says protocol.CancelActorEdge
	// (abandoned); an older Edge sends no actor, read as a person's.
	cause := CancelCause{Code: protocol.TermOperatorCancelled}
	if p.Actor == protocol.CancelActorEdge {
		cause = CancelCause{Code: protocol.TermAbandoned} // the station itself: "system:"+station
	}
	if order.Status == StatusCancelled {
		if d.finishCutCascade(env, order, p, cause) {
			return
		}
		d.dbg("cancel request: uuid=%s already cancelled", p.OrderUUID)
		return
	}
	if p.Intent {
		code, why, err := d.cancelRefusal(order)
		if err != nil {
			log.Printf("dispatch: cancel %s is not answered: where its bin is: %v", p.OrderUUID, err)
			return
		}
		if code != "" {
			d.dbg("cancel request: uuid=%s refused (%s): %s", p.OrderUUID, code, why)
			d.replies.SendError(env, p.OrderUUID, code, why)
			return
		}
	}

	// One door (CancelOrderWithCascade): the lane snapshot before the parent's
	// cancel deletes the reservations, then the parent before its children, so
	// no observer sees a `reshuffling` parent with half its legs cancelled. The
	// cascade is unconditional.
	// Scar: dispatch-cancel-parent-first
	// PIN: TestCancelOrder_CascadesAfterResume
	if err := d.CancelOrderWithCascade(order, stationID, p.Reason, cause); err != nil && !IsConcurrentTransition(err) {
		return // logged where it failed (LifecycleService.CancelOrder)
	}
	if !p.Intent {
		d.replies.SendCancelled(env, p.OrderUUID, p.Reason)
	}
}

// finishCutCascade finishes a cancel that a crash cut inside its cascade, for
// a parent the first run ended, and reports whether it ran. The inbox row is
// written after the handler, so the cancel is delivered again and meets a
// cancelled parent with live legs. The cascade runs with the lanes the parent
// still holds and answers as the first run would have; a leg whose bin has
// left its pickup is kept (splitLiftedLegs), so a repeat of a cancel that
// finished does nothing.
// PIN: TestRunTwice_CancelCutInsideTheCascade
// PIN: TestDeliveredLeg_CutCascade
func (d *Dispatcher) finishCutCascade(env *protocol.Envelope, parent *orders.Order, p *protocol.OrderCancel, cause CancelCause) bool {
	children, err := d.db.ListChildOrders(parent.ID)
	if err != nil {
		log.Printf("dispatch: cancel %s: list the legs of cancelled order %d: %v (a cut cascade is not finished)",
			p.OrderUUID, parent.ID, err)
		return false
	}
	var live []*orders.Order
	for _, child := range children {
		if !protocol.IsTerminal(child.Status) {
			live = append(live, child)
		}
	}
	cancel, _, _, err := d.splitLiftedLegs(live)
	if err != nil {
		cancel = live // the cascade's own rule: unreadable cancels every live leg
	}
	if len(cancel) == 0 {
		return false
	}
	log.Printf("dispatch: cancel %s from %s: order %d is cancelled with %d leg(s) live: a cancel cut inside its cascade, finished now",
		p.OrderUUID, env.Src.Station, parent.ID, len(cancel))
	d.cancelCompoundChildren(parent, env.Src.Station, p.Reason, cause, d.digLanesHeld(parent.ID))
	if !p.Intent {
		d.replies.SendCancelled(env, p.OrderUUID, p.Reason)
	}
	return true
}

// cancelRefusal is Core's "cannot" to a cancel that asks (OrderCancel.Intent):
// the order.error code and the sentence a person reads, or no code when
// the cancel goes ahead. It decides on the order's row and where its cart is
// (store.DB.OrderTrips), not on the station's copy of the status:
//   - ended another way (confirmed, failed, skipped): CancelRefusedEnded;
//   - its cart set down where the order takes it: CancelRefusedSetDown;
//   - not lifted, carried, or a stored plan that names no trip: no refusal.
//
// err is the database not answering where the cart is.
// PIN: TestHandleOrderCancel_AskingIsDecidedByWhereTheCartIs
func (d *Dispatcher) cancelRefusal(order *orders.Order) (code, why string, err error) {
	if protocol.IsTerminal(order.Status) {
		return protocol.CancelRefusedEnded, d.endedSentence(order), nil
	}
	trips, err := d.db.OrderTrips([]*orders.Order{order})
	if databaseFault(err) {
		return "", "", err
	}
	if err != nil {
		log.Printf("dispatch: cancel %s: where its cart is: %v (the cancel goes ahead)", order.EdgeUUID, err)
		return "", "", nil
	}
	if trips[order.ID] != domain.TripSetDown {
		return "", "", nil
	}
	return protocol.CancelRefusedSetDown, d.setDownSentence(order), nil
}

// setDownSentence is a set-down refusal's sentence: where the order set its
// cart down (the plan's final drop of each cart; the delivery node for an order
// whose carts the row does not hold) and when (the delivered row's time, or,
// for an order whose delivered write has not landed, the landing's write of
// its cart), and what to do instead.
func (d *Dispatcher) setDownSentence(order *orders.Order) string {
	var where []string
	for _, c := range order.FinalDrops() {
		if n := domain.StepNode(order, *c.DropStep); n != "" && !slices.Contains(where, n) {
			where = append(where, n)
		}
	}
	if len(where) == 0 {
		where = []string{order.DeliveryNode}
	}
	at := order.UpdatedAt
	if order.Status == StatusDelivered {
		if h, err := d.db.LatestOrderHistoryForStatus(order.ID, StatusDelivered); err == nil && h != nil {
			at = h.CreatedAt
		}
	} else if carts, err := d.db.CartsOfOrder(order.ID); err == nil {
		for i, b := range carts {
			if i == 0 || b.UpdatedAt.After(at) {
				at = b.UpdatedAt
			}
		}
	}
	return fmt.Sprintf("Not cancelled: its bin was set down at %s on %s. Confirm it at the station.",
		strings.Join(where, " and "), planttime.InSentence(at, d.plantZone))
}

// endedSentence is an ended order's refusal sentence: how it ended and when,
// the time from the ending's history row (the order's own row when there is
// none). It does not quote the ending's detail ("receipt:
// auto_confirm_timeout, count: 0"), which is history words, not a sentence for
// the person who pressed Cancel; that detail stays on the history row and in
// error_detail.
// PIN: TestHandleOrderCancel_AskingIsDecidedByWhereTheCartIs
func (d *Dispatcher) endedSentence(order *orders.Order) string {
	at := order.UpdatedAt
	if order.CompletedAt != nil {
		at = *order.CompletedAt
	}
	if h, err := d.db.LatestOrderHistoryForStatus(order.ID, order.Status); err == nil && h != nil {
		at = h.CreatedAt
	}
	return fmt.Sprintf("Not cancelled: the order had already ended, %s on %s.", order.Status,
		planttime.InSentence(at, d.plantZone))
}

// HandleOrderReceipt processes a delivery confirmation from ShinGo Edge.
func (d *Dispatcher) HandleOrderReceipt(env *protocol.Envelope, p *protocol.OrderReceipt) {
	stationID := env.Src.Station
	d.dbg("delivery receipt: station=%s uuid=%s type=%s count=%d", stationID, p.OrderUUID, p.ReceiptType, p.FinalCount)

	order, err := d.getOwnedOrder(env, p.OrderUUID)
	if err != nil {
		return
	}
	if _, err := d.lifecycle.ConfirmReceipt(order, stationID, p.ReceiptType, p.FinalCount); err != nil {
		d.dbg("complete order %d: %v", order.ID, err)
		return
	}
}

// HandleOrderRedirect processes a redirect request from ShinGo Edge, sent only
// from the Edge's manual-message page. RDS has no modify-destination call
// (docs/rds-api-reference.md): PrepareRedirect terminates the vendor order and
// a new one is created from the original source to the new destination. That
// is coherent only before dispatch, so a dispatched order is refused below.
// TestRedirect_MidTransit runs on the simulator and asserts only that the bin
// claim survives; it does not check the new plan. A mid-transit redirect would
// need a plan that drops the pickup and carries the held bin.
func (d *Dispatcher) HandleOrderRedirect(env *protocol.Envelope, p *protocol.OrderRedirect) {
	d.dbg("redirect: uuid=%s new_dest=%s", p.OrderUUID, p.NewDeliveryNode)

	order, err := d.getOwnedOrder(env, p.OrderUUID)
	if err != nil {
		code := "not_found"
		if readFailed(err) {
			code = "invalid_state" // which ends nothing on the Edge
		}
		d.replies.SendError(env, p.OrderUUID, code, refusedOrder(err))
		return
	}

	// Redirect is an edit only before the job reaches the fleet; after, the
	// recreate would send a loaded robot to fetch from the slot it emptied.
	// Refused here, before PrepareRedirect terminates the vendor order.
	// invalid_state, which the Edge treats as recoverable.
	if !order.PreDispatch() {
		// A repeat of a redirect that happened, cut by a crash after its fleet
		// create, answers as its first run did: a live order bound for the
		// asked node gets the ack, naming the source as PrepareRedirect
		// resolves it. An ended order is refused.
		// PIN: TestRunTwice_Redirect
		if order.DeliveryNode == p.NewDeliveryNode && !protocol.IsTerminal(order.Status) {
			if src, err := d.db.GetNodeByDotName(order.SourceNode); err == nil && src != nil {
				log.Printf("dispatch: redirect %s from %s: order %d is already bound for %s (%s): a repeat, answered with its ack",
					p.OrderUUID, env.Src.Station, order.ID, p.NewDeliveryNode, order.Status)
				d.sendAck(env, order.EdgeUUID, order.ID, src.Name)
				return
			}
		}
		d.dbg("redirect refused: order %d is %s — past the point where a redirect is an edit",
			order.ID, order.Status)
		d.replies.SendError(env, p.OrderUUID, "invalid_state",
			"this order has already been sent to the fleet and cannot be redirected; cancel it and re-issue")
		return
	}

	// A coordinated order cannot be redirected: PrepareRedirect rewrites the
	// destination and the recreate builds a two-block transport from the
	// columns, so an Edge-authored plan does not survive, gated lane or not.
	// Refused in Core, which owns the lane configuration; invalid_state, which
	// the Edge treats as recoverable.
	if order.Coordinated {
		d.dbg("redirect refused: order %d is coordinated — redirect would discard its step plan", order.ID)
		d.replies.SendError(env, p.OrderUUID, "invalid_state",
			"this order carries a multi-step plan and cannot be redirected; cancel it and re-issue")
		return
	}

	sourceNode, newDest, err := d.lifecycle.PrepareRedirect(order, p.NewDeliveryNode)
	if err != nil {
		if err.Error() == "no source node for redirect" {
			d.replies.SendError(env, p.OrderUUID, "redirect_failed", err.Error())
			return
		}
		if sourceNode == nil || newDest == nil {
			d.dbg("redirect dest %q not found: %v", p.NewDeliveryNode, err)
			d.replies.SendError(env, p.OrderUUID, "invalid_node", fmt.Sprintf("redirect destination %q not found", p.NewDeliveryNode))
			return
		}
		// Any other prepare failure (source + dest resolved, but PrepareRedirect
		// still errored) → generic redirect_failed.
		d.replies.SendError(env, p.OrderUUID, "redirect_failed", err.Error())
		return
	}
	if newDest == nil {
		d.dbg("redirect dest %q not found (post-prepare): %v", p.NewDeliveryNode, err)
		d.replies.SendError(env, p.OrderUUID, "invalid_node", fmt.Sprintf("redirect destination %q not found", p.NewDeliveryNode))
		return
	}

	// May this move happen now: the redirect's destination was never
	// admitted. EntryHeldBin, since the order holds its bin and never called the
	// finder for it. A refusal parks the pre-dispatch order in `queued`, still
	// holding its bin, and the scanner's held-bin path asks again.
	// PIN: TestRedirect_AsksAdmission
	if admitted, cause, laneName, aerr := d.AcquireLanesForOrder(order, sourceNode, newDest, EntryHeldBin); aerr != nil || !admitted {
		if aerr != nil {
			log.Printf("dispatch: redirect for order %d — lane admission could not be read: %v (holding)", order.ID, aerr)
			cause, laneName = CauseLaneAcquireError, newDest.Name
		}
		if lerr := d.ReleaseLanesForOrder(order.ID); lerr != nil {
			log.Printf("dispatch: release lanes for held redirect %d: %v", order.ID, lerr)
		}
		d.setQueueReason(order, protocol.QueueWaitingForSlot, cause, QueueParams{Destination: laneName})
		if perr := d.lifecycle.Park(order, "dispatcher"); perr != nil {
			log.Printf("dispatch: park redirected order %d: %v", order.ID, perr)
		}
		// The park's own write tells the station `queued` with the cause; a
		// park that was refused wrote nothing and tells nothing.
		d.dbg("redirect: order %d held at its new destination (%s)", order.ID, cause)
		return
	}

	if err := d.dispatchToFleet(order, env, sourceNode, newDest, Hand{}); err != nil {
		// The redirect's disposition is unchanged: a person typed this node and is
		// waiting on the reply, so a fleet refusal ends the request rather than
		// parking it. PrepareRedirect has already cancelled the vendor leg, so
		// there is nothing left in flight to reconcile.
		d.failOrder(order, env, "fleet_failed", err.Error())
	}
}

// HandleOrderIngest processes an ingest request: an audited manifest-only write
// that records + confirms the produced count on the target bin. It dispatches
// nothing — the produce-store leg went with the retired simple-produce mode.
func (d *Dispatcher) HandleOrderIngest(env *protocol.Envelope, p *protocol.OrderIngestRequest) {
	stationID := env.Src.Station
	d.dbg("ingest: station=%s uuid=%s payload=%s bin=%s source=%s", stationID, p.OrderUUID, p.PayloadCode, p.BinLabel, p.SourceNode)

	// Ingest is manifest-only: Core records the produced count via the audited
	// manifest write; there is nothing to dispatch.
	if lifecycleErr := d.lifecycle.ApplyIngestManifest(stationID, p); lifecycleErr != nil {
		// A rejected produce-finalize is an inventory-integrity event: the
		// operator finished a bin but Core did not record it. The Edge-side
		// SendError alone leaves nothing in the Core log with debug off, so the
		// dropped count is unforensicable after the fact. Log it loudly first.
		log.Printf("dispatch: ingest REJECTED station=%s uuid=%s payload=%s bin=%s source=%s: [%s] %s",
			stationID, p.OrderUUID, p.PayloadCode, p.BinLabel, p.SourceNode, lifecycleErr.Code, lifecycleErr.Detail)
		d.replies.SendError(env, p.OrderUUID, lifecycleErr.Code, lifecycleErr.Detail)
		return
	}
}

func (d *Dispatcher) failOrder(order *orders.Order, env *protocol.Envelope, errorCode, detail string) {
	stationID := env.Src.Station
	if err := d.lifecycle.Fail(order, stationID, errorCode, detail); err != nil {
		d.dbg("fail order %d: %v", order.ID, err)
	}
	d.sendError(env, order.EdgeUUID, errorCode, detail)
}

// SetPostFindHook installs a test-only hook the fulfillment scanner fires between
// Find and Claim — the single claim point after the claim-move to the scanner. Used
// for deterministic concurrency testing (a claim race must re-queue, never drop).
func (d *Dispatcher) SetPostFindHook(fn func()) {
	d.postFindHook = fn
}

// SetCompoundWrittenHook installs a test-only hook CreateCompoundOrder fires
// between the compound write and the parent's transition. Not for production use.
func (d *Dispatcher) SetCompoundWrittenHook(fn func(parentID int64)) {
	d.compoundWrittenHook = fn
}

// PostFindHook fires the installed find→claim hook (a no-op when none is set).
// Satisfies fulfillment.Dispatcher so the scanner can invoke it at its single
// claim point without importing the test seam directly.
func (d *Dispatcher) PostFindHook() {
	if d.postFindHook != nil {
		d.postFindHook()
	}
}

// SetPreHandHook installs a test-only hook fired just before a hand is acquired,
// the last point at which a second dispatcher can take the same order and make
// this one lose the status CAS. Nil in production.
func (d *Dispatcher) SetPreHandHook(fn func(orderID int64)) {
	d.preHandHook = fn
}

// SetPostBirthHook installs a test-only hook the wire door fires between its
// INSERT and its apply. Nil in production.
func (d *Dispatcher) SetPostBirthHook(fn func(orderID int64)) {
	d.postBirthHook = fn
}

// LaneLock returns the dispatcher's lane lock for external use.
func (d *Dispatcher) LaneLock() *LaneLock { return d.laneLock }

// LaneForNode reports the lane a node sits in, or nil when the node is not a
// lane slot. A read error is returned: a caller that cannot tell must fail
// closed. Exported for callers that create no Core order and so must answer
// without admission: the manual robot move (www/handlers_robots.go) and the
// call-over points check (engine.MaintenancePointProblems), whose rule is
// geometry: a lane point is refused. A caller with an order asks admission.
func (d *Dispatcher) LaneForNode(nodeID int64) (*nodes.Node, error) {
	return d.db.LaneForNode(nodeID)
}

// Lifecycle returns the dispatcher's lifecycle service for external use (e.g. auto-confirm).
func (d *Dispatcher) Lifecycle() *LifecycleService { return d.lifecycle }

// InstallFutilityDetector installs the rate-per-tuple detector (futility.go).
// Wired from the composition root after config load, like DebugLog —
// NewDispatcher takes no config, and the thresholds must come from YAML rather
// than a constant here.
//
// Named Install rather than Enable since the enabled flag was deleted: there is
// nothing to turn on, only a detector to hand its numbers to. It returns nil
// only on a config that describes no window to count over.
func (d *Dispatcher) InstallFutilityDetector(cfg FutilityConfig, logFn func(string, ...any)) *FutilityDetector {
	det := NewFutilityDetector(cfg, logFn, d.db)
	d.lifecycle.futility = det
	return det
}

// SetBinsRowsFunc wires the read of Core's current bins rows a refusal carries
// (protocol.OrderError.Rows). Set once, by the engine, when the dispatcher is
// built.
func (d *Dispatcher) SetBinsRowsFunc(fn func(names ...string) []protocol.NodeBinsRow) {
	d.binsRows = fn
}

// SetPlantZone wires the plant's zone, in which a refusal's sentence writes a
// time (cancelRefusal). Set once, by the engine, when the dispatcher is built.
func (d *Dispatcher) SetPlantZone(loc *time.Location) {
	d.plantZone = loc
}
