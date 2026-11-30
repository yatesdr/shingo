package dispatch

import (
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
	// waiter in, which the floor must not record as its own (C2b F6). Nil in
	// production; set directly by tests in this package.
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
	// ONE UNIT UNDER THE SCAN LOCK (door.go, F1): the decision, the birth, the
	// apply and the one acquire. The lock is taken before the decision, so the
	// dropoff gate the door decides with and the claim its acquire takes are
	// under one hold.
	d.door(func() { d.handleOrderRequest(env, p) })
}

// requestHeld reports whether Core already holds the order a request names for
// the station that sent it, and logs the repeat. The same station and the same
// order uuid are the same order (docket B11): the inbox row is written after
// the handler (middleware.NewInboxDedup), so a request whose first run was cut
// by a crash is delivered again and meets the order that run issued. Refused,
// it was answered internal_error (its INSERT collides on idx_orders_uuid), and
// an Edge that had heard nothing else of the order yet ended its row as failed
// while Core ran it. Answered with nothing instead: the order's own writes tell
// its station, a terminal one included (store/order_tell.go), and an order cut
// before its apply is pending, for the scanner's next pass. Another station's
// order under the uuid is not this one: that request goes on to its refusal, as
// before. One read on idx_orders_uuid per request. Pinned by
// TestRunTwice_OrderRequest and TestRunTwice_ComplexRequest.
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
	stationID := env.Src.Station
	if d.requestHeld(env, p.OrderUUID, "order request") {
		return
	}
	// The planner decides before the row is born, so the pick rides the INSERT
	// (orders.plan) and the scanner does not pick again (B3's first item). The
	// decision is applied to the born row below, as planTransport applied it.
	var decided *transportDecision
	order, payloadCode, lifecycleErr := d.lifecycle.CreateInboundOrder(stationID, p,
		func(o *orders.Order, payloadCode string, cart *bins.Bin) plan.Plan {
			if !d.planner.decidesAhead(o.OrderType) {
				return plan.Plan{}
			}
			dec := d.planner.decideTransport(o, payloadCode, cart)
			decided = &dec
			return dec.Plan()
		})
	if lifecycleErr != nil {
		if lifecycleErr.Err != nil {
			d.dbg("create inbound order %s: %v", p.OrderUUID, lifecycleErr.Err)
		}
		// The rows go with the sentence, so the Edge redraws the source from
		// Core's row before it shows the refusal.
		var rows []protocol.NodeBinsRow
		if d.binsRows != nil && len(lifecycleErr.Touched) > 0 {
			rows = d.binsRows(lifecycleErr.Touched...)
		}
		d.replies.SendRefusal(env, protocol.OrderError{OrderUUID: p.OrderUUID, ErrorCode: lifecycleErr.Code,
			Detail: lifecycleErr.Detail, Rows: rows})
		return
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
			return
		}
		d.failOrder(order, env, planErr.Code, planErr.Detail)
		return
	}
	if result == nil || result.Handled {
		return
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
	// never told `queued` (C1.1.2).
	switch {
	case result.Queued:
		d.parkBorn(order)
	case result.Buried != nil:
		d.acquireBorn(order, &SourceResult{Outcome: OutcomeReshuffle, Buried: result.Buried})
	default:
		d.acquireBorn(order, nil)
	}
}

// ErrParentGone is a dig refused because the order it was for had already
// ended: the store's refusal (store.ErrParentGone), named here for the scanner.
// The caller stops; it neither fails the order nor parks it.
var ErrParentGone = store.ErrParentGone

// PlanBuriedReshuffle plans and dispatches the reshuffle compound for an order
// whose source resolved BURIED in the fulfillment scanner. It is the only place a
// plain order's dig is planned: the wire door hands its buried pick to its one
// acquire, which plans it under the scan lock the door holds, before
// HandleOrderRequest returns (C1.1). Burial also arises over TIME — an order that
// waits with an accessible source can be buried by a later store — and the same
// arm serves both.
//
// PRECONDITION: the caller must have cleared the dropoff-capacity gate. A
// simple-retrieve reshuffle compound IS the delivery — PlanReshuffle's retrieve
// step leaves ToNode nil and compound.go backfills the parent's DeliveryNode —
// and compound children are dispatched by AdvanceCompoundOrder, which never
// re-checks capacity. So planning a reshuffle COMMITS the delivery, and may only
// be done against a destination already known clear. Scanner.tryFulfill checks
// CheckDropoffCapacity before it resolves the source, under scanMu, which is
// exactly that — and every plain dig is planned there, the door's included, so
// the precondition holds for every compound AdvanceCompoundOrder will ever
// dispatch (TestTwoHoldersThroughIntakeBuriedArm).
//
// Do NOT advance the compound after this returns: createCompound already
// dispatched the first child. Stacking a second advance is the 2026-05-27
// three-robots-in-one-corridor failure (see planBuriedReshuffle).
//
// An ErrReshuffleWait error means requeue and retry; anything else is structural
// and fails the order, matching intake's disposition on a non-transient planErr.
func (d *Dispatcher) PlanBuriedReshuffle(order *orders.Order, buried *BuriedError) error {
	if _, pe := d.planner.planBuriedReshuffle(order, buried); pe != nil {
		if pe.Transient() {
			return &ReshuffleWaitError{
				Cause:  reshuffleWaitCause(pe),
				Detail: pe.Detail,
				// THE PARAMS ARE ATTACHED HERE BECAUSE HERE IS WHERE THEY ARE
				// KNOWN. The scanner writes this park and holds neither the lane
				// nor the lane lock; it was writing only the payload, so a
				// lane-locked row said "storage rearranging" and named neither the
				// corridor nor the excavation holding it — the two facts an
				// operator needs and cannot get from the board.
				//
				// The complex path has named them since it existed
				// (complex_reshuffle.go). The plain path is what was thin.
				//
				// THE HOLDER RIDES HERE TOO, and it has to: the planner's own park
				// names it directly, but the SCANNER parks from this error and its
				// write lands on top. Without it the same wait read one way from the
				// planner and another from the plain path — reopening, one field
				// over, the split that "the promised cause survives the trip through
				// the wait error" closed for the CAUSE.
				Params: buriedWaitParams(d.db, d.laneLock, order, buried).withHolder(promisedHolder(pe.Err)),
			}
		}
		return pe
	}
	return nil
}

// ReshuffleWaitError is ErrReshuffleWait plus WHICH congestion it was.
//
// The sentinel alone tells a caller to wait; it does not tell the operator
// anything, and the callers were all writing the same blanket
// "reshuffle-congestion" onto the row. Three genuinely different waits — a lane
// reserved for someone else's dig, no free shuffle slot, a blocker bin claimed
// by an order that is carrying it out — arrived indistinguishable, with three
// different releasers and three different answers to "should I go look at it".
type ReshuffleWaitError struct {
	Cause  QueueCause
	Detail string
	// Params are the operator-facing facts about THIS wait — the lane, and the
	// dig holding it. Filled at the planner, where they are known; read by
	// ReshuffleWaitParams at the park site, which is in another package.
	Params QueueParams
}

// buriedWaitParams names the corridor and the excavation for a buried-source
// wait.
//
// DigOrderID IS BEST-EFFORT AND ZERO IS HONEST. digWaitFor reads the lane's
// EXCAVATION owner, and the §R.101 source-lock case has no excavation — the
// hold is a demand's, not a dig's. A zero there says "nothing is digging this
// lane on anybody's behalf", which is exactly the situation the releaser
// sentence had been lying about.
func buriedWaitParams(db *store.DB, laneLock *LaneLock, order *orders.Order, buried *BuriedError) QueueParams {
	p := QueueParams{}
	if order != nil {
		p.Payload = order.PayloadCode
	}
	if buried == nil {
		return p
	}
	// THE LANE NAME, WHICH THIS DID NOT CARRY. BuriedError holds the lane's ID,
	// not its name, and the name was simply left out — so every wait the SCANNER
	// parked read "Rearranging storage to reach PART-A" while the planner's own
	// park of the same wait read "Rearranging lane LSD_01 to reach PART-A". The
	// scanner's write lands on top, so the weaker sentence is the one an operator
	// sees, and the corridor — the single most useful fact in the wait — was
	// missing from the plain path entirely.
	//
	// A lane whose name cannot be read still gets its dig id and its holder: the
	// facts fail independently and half an answer beats none.
	if n, err := db.GetNode(buried.LaneID); err == nil && n != nil {
		p.Lane = n.Name
	}
	p.DigOrderID = digWaitFor(laneLock, buried.LaneID)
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
// park site outside this package. Falls back to the payload alone, which is
// what the plain path wrote before MG3-1b.
func ReshuffleWaitParams(err error, fallbackPayload string) QueueParams {
	var rw *ReshuffleWaitError
	if errors.As(err, &rw) {
		return rw.Params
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

// digBlockerCause picks between the two blocker waits. They share a planning
// code and differ in the only thing a wait is FOR: its releaser. A CLAIMED
// blocker has a robot driving it out, so the wait is that drive. A PROMISED one
// (§7's ranked take) was kept by a holder that outranked the dig and has no
// robot at all, so the wait ends when that demand takes its bin or ends.
//
// THE DISTINCTION TRAVELS ON THE ERROR, not on the code: codeBlockerClaimed is
// the same string as protocol.TermBlockerClaimed and serializes verbatim into
// orders.queue_reason, which is a persisted, compared contract — splitting it
// is a vocabulary change, not a bug fix.
//
// ONE SPELLING, TWO CALLERS, and that is the whole reason it is a function.
// planBuriedReshuffle parks with this cause directly; the scanner parks from the
// ReshuffleWaitError instead, re-deriving the cause and landing it on top of
// what the planner wrote. Forking in the planner alone left the plain path
// overwriting every promised park with dig-blocker-claimed — telling an operator
// to wait for a drive that had not started, which is exactly the wrong-name
// defect the cause vocabulary exists to prevent.
func digBlockerCause(err error) QueueCause {
	var refused *store.BlockerClaimedError
	if errors.As(err, &refused) && refused.Promised {
		return CauseDigBlockerPromised
	}
	return CauseDigBlockerClaimed
}

// promisedHolder is digBlockerCause's other half: WHO the dig is waiting behind,
// or 0 when this refusal is not the ranked one.
//
// Only the promised park names a holder. A claimed blocker's wait is a robot's
// drive and its sentence says so; naming the claimant there would change a
// sentence that is already true, for no gain. Zero is "not known", and the
// clause renders nothing — the same rule DigOrderID follows.
func promisedHolder(err error) int64 {
	var refused *store.BlockerClaimedError
	if errors.As(err, &refused) && refused.Promised {
		return refused.HolderID
	}
	return 0
}

// ErrReshuffleWait reports planning-time CONGESTION rather than a fault: the
// reshuffle cannot be planned RIGHT NOW, but will be plannable once other work
// clears. Two causes, both routine:
//
//   - the lane is mid-reshuffle for ANOTHER order (lane_locked) — the ordinary
//     shape when two queued orders are buried in the same lane;
//   - there is no free shuffle slot to park the blockers in (no_shuffle_slot) —
//     a slot frees as soon as any other order releases one.
//
// Callers WAIT and retry. They must NOT fail the order: "no room to dig right
// now" is not a broken lane, and demand never terminates for congestion. The
// no-shuffle-slot half used to fail terminally at intake — sim order 21 on the
// 2026-07-10 houseserver run died that way — and the fix belongs here, because it
// is only actually FIXED once the scanner can re-plan on a later tick.
//
// A sentinel (rather than an exported predicate over the unexported
// planningError) so callers outside the package — and their tests — can both
// match it with errors.Is and construct it.
var ErrReshuffleWait = errors.New("reshuffle not plannable yet")

// dispatchToFleet sends the order and acks the station that asked, when that
// station has a row for it (a dig's leg is acked to nobody). IT RETURNS
// THE REFUSAL RATHER THAN DISPOSING OF IT, and that is the same rule
// handoverToFleet states one layer down: "FAILING THE ORDER IS THE CALLER'S JOB
// … the callers already do it and they do it differently."
//
// It used to call failOrder itself, which made one disposition — terminal —
// binding on both callers, and the two are not alike:
//
//   - THE REDIRECT has a person waiting on a reply. A fleet that will not take
//     the order is the end of that request, and the operator is told.
//   - A COMPOUND LEG has no person and no reply. Failing it fails the parent
//     through the sibling cascade (HandleChildOrderFailure), and the parent IS
//     the demand — so a robot-system blip terminated a demand for congestion,
//     which is the one thing the wait-not-fail rule forbids. `51a97a56` fixed
//     exactly this on the plain path (DispatchDirect) and the dig path, whose
//     only caller is this function, never got it.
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

// payloadForDispatch answers what the robot is actually being asked to carry.
//
// Two fleet-facing decisions are made from it, both immediately below: the robot
// GROUP — which robots are eligible to take the job — and the advanced load
// sequence. A move order carried no payload at all. Nothing wrote one: the
// operator is not asked, and the planner resolves the source bin without writing
// its payload back. So every move in the plant has been dispatched against the
// vendor's default robot group.
//
// That is a capability question, not a label. A payload that needs a 1500 kg
// robot could be handed to a 600 kg one, and nothing in the system would say so.
//
// When the order does not name a payload, the BIN does. By the time this runs
// the order names its bin — the fulfillment scanner writes bin_id at claim time
// immediately before dispatching, and the bin-move door stamps it at creation —
// so this reads the carrier that is actually about to be picked up. That is why
// this sits here and not in the planner: the planner's resolved bin is advisory
// (its own doc says so; the scanner's re-find is authoritative), and the
// bin-move door never goes through the planner at all. This is the one place
// every simple-transport door passes through, on the way to the only two reads
// that care.
//
// AN EMPTY-INTENT ORDER IS DELIBERATELY EXCLUDED. An empty carrier is generic on
// purpose — Edge ships a blank code so the bin is not pre-tagged and the real
// payload binds at load time (lookupPayloadMeta in shingo-edge documents the same
// rule from the other side). Stamping a leftover code off a carrier that is
// supposed to be empty would re-tag it, and the tag would then pick the robot.
//
// The value is written back to the order, best-effort, so the row says what
// moved — the orders table is where "how much of payload X moves" gets answered.
// A failed write still dispatches with the right group; the reverse would be the
// bad trade.
func (d *Dispatcher) payloadForDispatch(order *orders.Order) string {
	if order.PayloadCode != "" || SourcesEmpty(order.SourceIntent) {
		return order.PayloadCode
	}
	// Read the bin id fresh. The scanner writes it moments before calling here,
	// and after the snapshot the caller is holding — so the copy in hand is
	// routinely nil when the database already knows the answer.
	// The order's carts as written moments ago (the copy in hand is routinely
	// stale): its one cart, or of several the one its plan leaves at its
	// process node — the material the order is for.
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
// is free to choose — which is every order in the plant except a carried-bin
// recovery.
//
// KEYED ON THE INTENT, NOT ON robot_id BEING SET. orders.robot_id is written
// when the fleet ASSIGNS a robot, so it is populated on most live orders; using
// it as the pin would re-pin every redispatch to whichever robot happened to
// take the job last time, quietly turning fleet assignment off across the
// plant. On an on-deck order robot_id is written by the CREATOR and means the
// opposite thing: this robot and no other.
func pinnedVehicleFor(order *orders.Order) string {
	if order == nil || order.SourceIntent != SourceIntentOnDeck {
		return ""
	}
	return order.RobotID
}

// robotGroupForPayload resolves the SEER robot-dispatch group configured on a
// payload template (→ rds.SetOrderRequest.Group). An empty code, an unknown
// payload, or a lookup error degrades to "" (the vendor's default robot
// assignment) — a robot-group lookup must never block material flow.
//
// THIS IS NO LONGER THE CAPABILITY DECISION. robotGroupForOrder
// (dispatch/robot_group.go) is, and it reads the BIN, because how full the bin
// is decides which robots can carry it. This function is what remains for the
// one case where there is no bin to read: the order's payload, and nothing
// else, exactly as every dispatch resolved it before the near-empty
// relaxation existed. Call robotGroupForOrder, not this.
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

// loadSequenceForPayload resolves a payload's configured advanced load sequence
// (F4c): its ordered binTask names and the one that lifts. nil when the payload
// has none (the field is empty), the payload is unknown, the named sequence
// isn't in the registry, or it names no binTask. A nil result means the load leg
// emits today's single JackLoad block, unchanged. Like robotGroupForPayload it
// never blocks material flow: any lookup failure degrades to nil — config-time
// validation and RDS's 50001 order-issue rejection are the guards, not the
// dispatch hot path.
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

// dispatchToFleetCore contains the shared fleet dispatch sequence: generate
// vendor order ID, build the plan-shaped blocks, create the fleet order (no-wait,
// Complete=true single-shot), update vendor state, transition lifecycle, emit
// event. Both dispatchToFleet (Kafka/envelope path) and DispatchDirect
// (UI/scanner path) call this core.
//
// A simple order's plan [pickup@src, dropoff@dst] is a 2-block no-wait staged
// order — the same shape the complex tail builds, just Complete=true. The blocks
// come from buildTransportPlan (the plan-builder the simple planner emits) via
// the one block builder (orderBlocks), so simple and complex share one create
// primitive (CreateOrder); the only difference is the Complete flag.
// blockId/goodsId differ from the old dedicated transport primitive, but SEER
// acts only on location + binTask (blockId/goodsId are cosmetic) — both
// preserved here.
//
// It is also the single fleet-create seam for every plain order, which is why the
// gated-lane valve branches HERE rather than in the scanner: routing on the
// destination at the one create site is what makes "every lane-bound order ships
// unsealed" structurally true, instead of true-for-the-callers-we-remembered. Both
// callers (Kafka/envelope and UI/scanner) inherit it.
func (d *Dispatcher) dispatchToFleetCore(order *orders.Order, sourceNode, destNode *nodes.Node, hand Hand) (string, error) {
	payloadCode := d.payloadForDispatch(order)

	// A HOME CLEAR'S TRADE LEG SHIPS THE PLAN IT WAS BORN WITH, the dig dwell's
	// sibling: [pickup, wait(vacate), drop], so the create is its lift alone,
	// unsealed, and the robot stands under its lifted bin until Core appends the
	// drop on its partner's lift (clear_home.go, issueClearTrade).
	//
	// It skips the splice (a trade never touches a lane), so the turn rule is
	// asked here: a trade whose lift is at a node that turns the table gets its
	// turn wait in front of the lift too.
	if held, ok := heldTradePlan(order); ok {
		turned, tErr := d.spliceTurnWaits(held)
		if tErr != nil {
			return "", tErr
		}
		return d.dispatchHeldTrade(order, turned, sourceNode, payloadCode, hand)
	}

	// BUILD THE PLAN, THEN SPLICE IT. One rule for every order type: a plain
	// order has no steps_json at this point, so its plan is built here and then
	// goes through the SAME spliceCoreWaits a coordinated order's authored plan
	// goes through at complex_dispatch.go. The valve stopped authoring.
	//
	// The two conditions that used to sit here -- `gated && !order.Coordinated`
	// on the destination, and a mirror of it on the source -- are gone. They were
	// INERT: a coordinated order never reaches this function (the scanner branches
	// on IsCoordinated to DispatchPreparedComplex, whose create is
	// dispatchComplexToFleet), so deleting them changes nothing and is tidying
	// rather than the mechanism. The mechanism is the splice, and it is installed
	// at both create sites.
	//
	// No-op for a plan that enters no lane: the walk finds no lane step, so the
	// plan comes back unchanged and the sealed path below runs byte-identically.
	// A plan that enters a lane is always gated, since every lane carries a mark
	// (store/nodes/marks.go: a lane is never without a waiting spot).
	// THE DESTINATION-DEFERRED LEG BUILDS A DIFFERENT PLAN, AND THE SAME VALVE
	// SHIPS IT.
	//
	// A dig leg whose destination is chosen at release has no dropoff step to
	// build, so its plan is [pickup, wait@shallowest-slot] and it must go out
	// UNSEALED — a sealed order ending in a Wait block is a robot nothing can ever
	// append to. That is true whether or not the lane carries a gate mark, which
	// is why the dwell supplies its own lane target: the mark decides where an
	// INBOUND robot waits and has nothing to say about an outbound one.
	//
	// When the lane IS marked, the splice below inserts the inbound wait ahead of
	// the pickup and returns that mark as the first gate — the create stops
	// outside, the robot is admitted, enters, lifts, and dwells at the second
	// wait. Two waits, one plan, released independently: the multi-gate shape rule
	// 2 already builds.
	plan, _, dwelling, err := d.digDwellPlan(order, sourceNode)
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
	// A GATED ORDER'S PLAN IS PERSISTED (the valve, buildUnsealedCreate), so its
	// cart's rows are written against the plan it will run, by the walk: the
	// lane wait moves the pickup, a dig leg's tail-less drop becomes a dwell and
	// its lift an open one, and a cart already on the robot is in hand from the
	// start. An order that is not gated keeps the plan its endpoints imply, which
	// its rows were written against.
	//
	// THE CAUSE GOES ON THE ROW HERE, because neither caller downstream can name
	// this one. A failed write is a database error; both of this function's
	// callers treat any error from it as a FLEET refusal, which is the vocabulary
	// they were built for — the scanner parks under fleet-unavailable (a wait, so
	// wait-not-fail holds, but the sentence is wrong), and the redirect door
	// fails the row because a person is waiting on the reply. Writing the real
	// cause at the moment it happens is the only place the truth is still known.
	//
	// A PLAN THAT GAINED A TURN WAIT is persisted the same way (it goes out
	// unsealed), so its rows are written against it too.
	turned := hasTurnWait(spliced)
	if gated || turned {
		if rErr := d.recordCartsForPlan(order, spliced); rErr != nil {
			log.Printf("dispatch: order %d — could not write its carts against the spliced plan: %v", order.ID, rErr)
			d.setQueueReason(order, protocol.QueueWaitingForSlot, CauseReadFailed, QueueParams{})
			return "", rErr
		}
	}
	loadSeq := d.loadSequenceForPayload(payloadCode)
	// THE LOAD SEQUENCE CANNOT RIDE A TURN. F4c expands only the create's
	// pickups, and at a turn node the lift is in an append, which is never
	// expanded: the sequence would be silently dropped. So the order waits, named.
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

	vendorOrderID := mintVendorOrderID(order.ID)

	// F4c: expand the load leg into the payload's configured binTask sequence
	// (nil for an unconfigured payload → byte-identical single JackLoad block),
	// the sequence resolved once, above. The carts are read once, for the
	// robot group and the carrier keys both.
	carts := d.capabilityBins(order)
	blocks := d.orderBlocks(order, vendorOrderID, createRun(plan, plan, carts), loadSeq)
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
		Complete: true, // no-wait: the fleet completes the order once its 2 blocks finish
	}

	// payload= and robot_group= stay on this line because together they name what
	// the job carries and which robots may take it. A blank group is the vendor
	// default — any robot — which is the right answer for an unrestricted part
	// and the wrong one for a heavy part whose payload never made it onto the
	// order. Distinguishable only if both are recorded.
	//
	// WHY the group came out this way is a separate line, emitted by
	// robotGroupForOrder at the moment it decides: the bin, its count, and the
	// rule that fired. It lives there rather than here because this line exists
	// on the plain path only, and the complex and gated paths need the same
	// answer recorded.
	d.dbg("fleet dispatch: order=%d vendor_id=%s from=%s to=%s priority=%d payload=%q robot_group=%q",
		order.ID, vendorOrderID, sourceNode.Name, destNode.Name, priority,
		payloadCode, req.RobotGroup)

	// HOLD B, THE TAKE HALF, ON THE PLAIN PATH — the other half of the
	// unification. Admission now asks "is anyone inside this lane" for plain
	// orders (admission.go, skipsForPlainEntry), and that question is meaningless
	// while the asker never appears in the answer: before this, TakeLaneOccupancy
	// had exactly one caller (compound.go), so the only presence Core recorded was
	// a reshuffle leg's.
	//
	// HERE and not in the scanner, because this is the fleet-create seam every
	// plain order passes through — both callers inherit it, the same reason the
	// gate valve branches here. Core's own decision to send IS the entry moment
	// (TakeLaneOccupancy), and this is where that decision becomes irreversible.
	//
	// BEFORE the handover, so there is no window where a robot is committed and
	// its presence unrecorded — a lane whose occupancy could not be WRITTEN would
	// read empty to the next order, which is the same collision from the other
	// side. The failure arms below are what make taking first safe.
	// Record the presence, then claim, commit and name it — commitToFleet
	// (fleet_handover.go) is the seam every arm goes through, and both rules that
	// used to be spelled out here live in it now: take before the handover, and
	// release on every failure except a lost CAS. The pre-dispatch terminal
	// re-read that used to sit here is absorbed by the CAS, which asks a strictly
	// stronger question atomically.
	if err := d.commitToFleet(order, req, "dispatcher", hand, sourceNode, destNode); err != nil {
		return "", err
	}

	d.dbg("order %d dispatched as %s (%s -> %s)", order.ID, vendorOrderID, sourceNode.Name, destNode.Name)
	d.emitter.EmitOrderDispatched(order.ID, vendorOrderID, sourceNode.Name, destNode.Name)
	return vendorOrderID, nil
}

// DispatchDirect dispatches an order to the fleet without a protocol envelope.
// Used for orders created internally (e.g. direct orders from the UI) and
// from the fulfillment scanner after a bin claim resolves.
//
// DemoteAfterFleetRefusal is THE ONE DOOR every fleet refusal goes through.
//
// A fleet refusal is a blip: everything fired, the order got all its claims, and
// the failure landed with RDS. So it is not failed and its paper is not burned —
// armor off, paper demoted, pointer kept, back in the line under a named cause.
// On a blip it re-wins its own uncontested bin seconds later; in a real outage
// the paper yields by rank like everyone else's (§8).
//
// It replaced four rollback arms with three release policies between them, one
// of which built the pointer wedge AssertNoPointerWedge found — see "one door
// for every fleet refusal, armor off, paper kept".
//
// ── THE CLAUSES ───────────────────────────────────────────────────────────
//
// THE ASK AND THE ARMOR GO FIRST, TOGETHER, AND NOT HERE. A refusal the fleet
// answered reaches this door as AskClosed: the handover closed the order's ask
// and demoted its hard holds in one transaction (refuseAsk) before it returned,
// because closing the ask makes the order acquiring again, and a demote after
// that could release the holds a second pass had just taken. An order whose ask
// is still open (that write failed) is held as asked, for a person, and this
// door writes nothing on it.
//
// LOST CAS TOUCHES NOTHING. IsConcurrentTransition means another caller owns
// this order and is dispatching it; writing a cause or releasing its holds would
// describe the loser's failure on the winner's live row. Same rule, same reason,
// as the occupancy release in commitToFleet.
//
// THE WAIT, TOLD ONLY IF IT CHANGED; THE STATUS ONLY FROM `pending`. The cause
// goes on the row first because `queued` refuses a row without one
// (WaitWithoutCause, C1.1.5). An order on its first refusal is `pending` and
// parks `queued`, which tells its station the wait; one already `queued` stays
// there, and its station hears the new cause only when the cause changed
// (WriteQueueDetail short-circuits an unchanged one, and the store tells a wait
// only when it changed). A refusal after the first therefore tells nothing:
// the order never left the status its station holds.
//
// The order keeps its paper and its bin pointer, holds no claim, so the dropoff
// gate counts it for nothing (orders.InFlightForDropoffSQL reads holders) and it
// re-competes for its node. What stops a refusal burst double-booking a node
// when the fleet comes back is the gate re-run: the scanner runs the dropoff
// gate before it routes a held-bin order to dispatchHeldBin, and the hand takes
// the claim before the fleet call, so the first order to re-dispatch claims and
// every other order bound there parks behind it. Pinned by
// TestFleetRecovery_TwoDemotedOrdersToOneLineOnlyOneGoes (engine).
//
// THE CAUSE IS THE CALLER'S, AND THERE ALWAYS IS ONE (F5). The callers differ —
// the scanner parks under fleet_unavailable or its ngrp-resolve carve-out, a
// compound leg under fleet_unavailable — but every one of them waits, so every
// one names why. A door with a person waiting does not come here: it fails the
// row (a legal edge from `pending` or `queued`). An empty code is refused and
// nothing is undone; dispatchDirect returns the refusal to its caller and undoes
// nothing itself.
//
// A REFUSAL BEFORE ANY ASK (a synthetic destination or an undeclared lane,
// refused at the commit seam; refusal is not AskClosed) took no hand. Its armor,
// if it holds any (a compound leg is born holding its part of the parent's
// hand), is demoted here, after the status, as every refusal's was.
//
// The cause is FLOORED, NOT EVENTED. causeReleasers records a reasoned absence
// for fleet-error — "the fleet became willing" is not an event — so nothing here
// subscribes anything, and the releaser is the ordinary scanner pass.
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

// FleetRefusalCause names the wait a fleet-refused order is about to park under,
// for a caller that parks. It is the shared spelling of one carve-out.
//
// A refusal is `fleet-error` — "Robot system not responding — retrying" — UNLESS
// THE FLEET WAS NEVER ASKED. A synthetic destination is refused at the commit
// seam before any create, so fleet_unavailable there would state a robot-system
// outage that is not happening and send whoever reads the row to the wrong system
// entirely. That is the blank-wait problem one level up: not an absent cause, a
// confidently wrong one. It parks under the cause planning already writes for the
// same fact, so the two cannot drift.
//
// It is a function rather than a comment repeated at each park because it WAS a
// comment repeated at each park — the two scanner arms carried the carve-out
// separately, and the door's other two callers carried neither.
//
// A fleet that ANSWERED with its own refusal (fleet.VendorError) has its words
// carried onto the wait — "Fleet refused: RDS error N: … — retrying" — because
// "not responding" is false of a system that just responded.
func FleetRefusalCause(err error, destination string) (protocol.QueueCode, QueueCause, QueueParams) {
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

// Callers reach this function with the order `pending` (its first hand) or
// `queued` (a parked order asked again); both go straight to `dispatched` in the
// hand (v4 §2.6).
//
// Returns the vendor order ID on success.
//
// DispatchDirect takes no hand beyond the occupancy and the status: it is for a
// caller whose bins are already held. A caller that soft-held a bin and a slot
// and wants them made hard with the dispatch uses DispatchHand.
func (d *Dispatcher) DispatchDirect(order *orders.Order, sourceNode, destNode *nodes.Node) (string, error) {
	// THE SAME RULE AS THE HAND'S (RULINGS-C2c-run-through §3.2): a plain drop
	// into a lane of a group that Core chose is a group drop, whichever door
	// sends it, so its plan keeps the group and the group's pass releases it.
	// It takes nothing here: the caller holds what it holds.
	var hand Hand
	if destNode != nil && destNode.Name == order.DeliveryNode {
		if storage, lane := storageDropoffOf(d.db, destNode); storage && plainGroupDrop(order, lane) {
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
	// has no slot reservation to confirm, and a loader window's row stays pending
	// to the order's end (holdPosition). Same test the split confirm used.
	//
	// A GROUP DROP IS NOT (RULINGS-C2c-run-through §3.2: a plain store into a
	// group is a group drop): its slot stays paper and the release takes the
	// slot the group's pass chooses, as a complex group drop's does
	// (handFromComplexPlan). The storage question is asked of the node in hand,
	// so the lane it stands in comes with it at one read.
	if destNode != nil {
		if destNode.Name != order.DeliveryNode {
			if isStorageDropoff(d.db, order.DeliveryNode) {
				hand.Slots = []HandSlot{{Node: destNode}}
			}
		} else if storage, lane := storageDropoffOf(d.db, destNode); storage {
			if plainGroupDrop(order, lane) {
				hand.DropGroup = lane.ParentName
			} else {
				hand.Slots = []HandSlot{{Node: destNode}}
			}
		}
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
	// IT DOES NOT TERMINALIZE ON A FLEET REFUSAL, AND IT DOES NOT UNDO ITS OWN
	// MOVE EITHER: it returns the refusal, and the caller disposes (F5). The hand
	// CASes the order to `dispatched` before the fleet create, deliberately, so a
	// refused create leaves it `dispatched` with no vendor order — a state nothing
	// tracks — until the caller moves it. The callers differ, which is why it is
	// theirs: the scanner and a compound leg wait (DemoteAfterFleetRefusal, under a
	// cause they name, `dispatched → queued`); a door with a person waiting fails
	// the row from `dispatched`, a legal edge. Undoing here used to mean an undo
	// with no cause on it — a `sourcing` row nobody could explain for a moment,
	// which under C1 would be a cause-less `queued`.
	//
	// A REFUSED HAND IS NOT A FLEET REFUSAL. It held nothing — the hand rolled
	// back — and the order never left pending/queued. It goes back to the caller
	// to park. An ended order or a gone named bin (NotAWait) held nothing either;
	// it goes back to the caller to stop or skip. A lost CAS (another caller owns
	// the order) likewise goes back untouched.
	return d.dispatchToFleetCore(order, sourceNode, destNode, hand)
}

// checkOwnership verifies the envelope sender owns the order.
// Core-role senders (e.g. UI-initiated actions) are always allowed.
//
// A COMPOUND CHILD IS NEVER STATION-COMMANDABLE. `ParentOrderID != nil` means
// Core created this order as a step of something it is running — a reshuffle leg
// — and no station has standing to release, cancel, redirect or file a receipt
// against one. All four handlers behind getOwnedOrder inherit this.
//
// It is needed because the requester does NOT mean what the comparison below
// assumes for such an order. A leg inherits its parent's station (compound.go),
// and the parent is a real station-originated retrieve, so the comparison passes. And a
// station can genuinely hold a row for a leg: the reconcile heals an Edge with
// every active order for the asking station (CoreDataService.unlistedFor →
// ListActiveOrdersByStation), and that query carries no parent filter, so legs are
// projected down and Edge creates rows for them.
//
// The requester is doing three jobs — authorization, addressing, attribution —
// and only the first is wrong here. Hence a separate structural discriminator
// rather than blanking the column: blanking would lose the audit actor on the compound
// Fail/Cancel paths, and a new originating-station column would duplicate
// origin_id/origin_class, which is already copied parent→child.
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
	// envelope with no station would own every actor's order. Pinned by
	// TestPinDispatch_OwnershipBySender.
	return env.Src.Station == order.Requester()
}

// getOwnedOrder fetches an order by UUID and checks ownership. Returns the
// order and true on success, or nil and false if the order was not found or
// the sender does not own it (with appropriate logging in both cases).
// Callers handle the false case with their own error response.
func (d *Dispatcher) getOwnedOrder(env *protocol.Envelope, orderUUID string) (*orders.Order, bool) {
	order, err := d.db.GetOrderByUUID(orderUUID)
	if err != nil {
		d.dbg("order %s not found: %v", orderUUID, err)
		return nil, false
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
		return nil, false
	}
	return order, true
}

// HandleOrderCancel processes a cancellation request from ShinGo Edge.
//
// TWO KINDS OF CANCEL (final brief 5b). One that asks (OrderCancel.Intent)
// comes from a station that has not ended its row and waits for Core's word:
// Core decides it (cancelRefusal), and its answer is the terminal write's own
// tell when it cancels, or one order.error when it does not; the dispatcher's
// own order.cancelled is not sent. One that does not ask comes from a station
// that ended its row before it sent (an older Edge) or from a raw Kafka Direct
// envelope: a decision already applied, which Core follows as it always has,
// answer and all (final brief 1f). Both are pinned, one row each, by
// TestHandleOrderCancel_AskingIsDecidedByWhereTheCartIs, and run twice by
// TestRunTwice_Cancel.
func (d *Dispatcher) HandleOrderCancel(env *protocol.Envelope, p *protocol.OrderCancel) {
	stationID := env.Src.Station
	d.dbg("cancel request: station=%s uuid=%s reason=%s asks=%t", stationID, p.OrderUUID, p.Reason, p.Intent)

	order, ok := d.getOwnedOrder(env, p.OrderUUID)
	if !ok {
		d.replies.SendError(env, p.OrderUUID, "not_found", "order not found or access denied")
		return
	}
	// CODED BY WHO DECIDED IT. Every Edge door but one is a person's — the abort
	// button, the changeover abandon / cancel / start paths — and sends no
	// actor: operator_cancelled, without a name (Core knows a station asked, not
	// who at it). The Edge's idle rule, which sends back robots parked at a line
	// that has counted nothing for its hour, says so with
	// protocol.CancelActorEdge: abandoned, the machine's. An older Edge sends no
	// actor and every cancel reads as a person's, as it always did.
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
		if code, why, refused := d.cancelRefusal(order); refused {
			d.dbg("cancel request: uuid=%s refused (%s): %s", p.OrderUUID, code, why)
			d.replies.SendError(env, p.OrderUUID, code, why)
			return
		}
	}

	// THE PARENT GOES FIRST, and the order is load-bearing rather than stylistic.
	//
	// It used to cancel the children first. Every child cancel fires
	// EventOrderCancelled SYNCHRONOUSLY, and the lane-clearing subscribers react to
	// it — RedriveHeldCompoundLegs calls AdvanceCompoundOrder on the very compound
	// being torn down. Those observers found a parent that still read
	// `reshuffling` with half its legs cancelled: a half-torn-down compound that
	// looks exactly like a live one.
	//
	// Harmless while the only reaction was to re-admit a leg. It stopped being
	// harmless with the dissolve disposition: the redrive admitted the next leg,
	// hit a reachability refusal, DISSOLVED the dig, and the terminal arm then
	// raced the parent's own cancel to a `failed` finish. An operator asked for
	// cancelled and got failed.
	//
	// Cancelling the parent first makes the teardown atomic from every observer's
	// point of view: the first thing anyone can see is a parent that has left
	// `reshuffling`, which is precisely what the dissolve and the terminal arm
	// check before doing anything. Nothing is lost by the swap — the children are
	// still cancelled unconditionally on the next line, so their fleet orders are
	// still cancelled, their bins still unclaimed, and the lane still released.
	//
	// The cascade is UNCONDITIONAL, and stays that way. It used to be gated on
	// order.Status == StatusReshuffling, which is brittle: once a complex parent
	// resumes to Queued (lifecycle.ResumeCompound), a cancel against the Queued
	// parent skipped the cascade and orphaned still-running children.
	// cancelCompoundChildren is idempotent for non-compound orders —
	// ListChildOrders returns an empty slice and the loop no-ops — so the
	// unconditional call costs one extra SELECT per cancel of a plain order.
	// ONE DOOR. It takes the lane snapshot before the parent's cancel deletes the
	// reservations that are the lock, then cancels parent-then-children in that
	// order. See CancelOrderWithCascade for why both orderings matter and why
	// they are in tension.
	d.CancelOrderWithCascade(order, stationID, p.Reason, cause)
	if !p.Intent {
		d.replies.SendCancelled(env, p.OrderUUID, p.Reason)
	}
}

// finishCutCascade finishes a cancel cut inside its cascade, for a parent the
// cancel's first run ended (docket B11), and reports whether it ran. The inbox
// row is written after the handler (middleware.NewInboxDedup), so a cancel cut
// by a crash between the parent's ending and its legs' is delivered again and
// meets a cancelled parent with live legs. Left alone, a dispatched leg drives
// its job to its end with the parent's lane already let go (the lane goes with
// the parent's ending), and the pending legs wait for the compound's next
// advance, whose terminal-parent arm cancels them (AdvanceCompoundOrder). When
// the cascade has a leg to cancel, it runs as the first run's would have, with
// the lanes the parent still holds, and the station is answered as that run
// would have answered it: order.cancelled to a cancel that does not ask, and
// to one that asks nothing beyond the legs' own tells (final brief 5b). A leg
// whose bin has left its pickup, carried or set down, is kept, as the cascade
// keeps it (splitLiftedLegs), so the repeat of a cancel that finished has
// nothing to cancel and does nothing: no fleet stop, no second answer. Pinned
// by TestRunTwice_CancelCutInsideTheCascade and TestDeliveredLeg_CutCascade.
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

// cancelRefusal is Core's "cannot" to a cancel that asks (OrderCancel.Intent,
// final brief 5b): the order.error code and the sentence a person reads, or
// refused=false when the cancel goes ahead. It decides on the order's row and
// where its cart is (store.DB.OrderTrips, final brief 1b); the station's own
// copy of the status is not a vote. An order already cancelled never reaches
// it (HandleOrderCancel answers that one as done).
//   - Ended another way (confirmed, failed, skipped): CancelRefusedEnded.
//   - Its cart set down where the order takes it (delivered, or landed with its
//     claim released while the order still reads in_transit):
//     CancelRefusedSetDown. There is nothing left to stop; the order ends by
//     its confirm.
//   - Not lifted, or carried: no refusal. A station may stop a carrying robot.
//   - A trip that cannot be read: no refusal. Core never refuses the cancel of
//     an order it cannot show is set down, so one still on its way is not
//     refused.
//
// Pinned, one row each, by TestHandleOrderCancel_AskingIsDecidedByWhereTheCartIs.
// The trip read costs one statement, only for a live order that is not
// delivered and carries a cart (OrderTrips answers the rest from the row); a
// refusal reads one more, for its sentence's time.
func (d *Dispatcher) cancelRefusal(order *orders.Order) (code, why string, refused bool) {
	if protocol.IsTerminal(order.Status) {
		return protocol.CancelRefusedEnded, d.endedSentence(order), true
	}
	trips, err := d.db.OrderTrips([]*orders.Order{order})
	if err != nil {
		log.Printf("dispatch: cancel %s: where its cart is: %v (the cancel goes ahead)", order.EdgeUUID, err)
		return "", "", false
	}
	if trips[order.ID] != domain.TripSetDown {
		return "", "", false
	}
	return protocol.CancelRefusedSetDown, d.setDownSentence(order), true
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
	return fmt.Sprintf("Not cancelled: its cart was set down at %s on %s. Confirm it at the station.",
		strings.Join(where, " and "), d.plantTime(at))
}

// endedSentence is an ended order's refusal sentence: how it ended and when,
// the time from the ending's history row (the order's own row when there is
// none).
//
// NOT CORE'S REASON (brief G D, DOCKET R146a). The ending's detail, e.g.
// "receipt: auto_confirm_timeout, count: 0", is history words, not a
// sentence for the person who pressed Cancel; it stays where it was written,
// on that history row (the order page's history, the detail read's History)
// and the order's error_detail. Pinned by
// TestHandleOrderCancel_AskingIsDecidedByWhereTheCartIs's ended rows.
func (d *Dispatcher) endedSentence(order *orders.Order) string {
	at := order.UpdatedAt
	if order.CompletedAt != nil {
		at = *order.CompletedAt
	}
	if h, err := d.db.LatestOrderHistoryForStatus(order.ID, order.Status); err == nil && h != nil {
		at = h.CreatedAt
	}
	return fmt.Sprintf("Not cancelled: the order had already ended, %s on %s.", order.Status, d.plantTime(at))
}

// plantTime writes a time for a person at the plant: its date and clock in the
// plant's zone, with the zone, so a Core with no zone set says UTC rather than
// passing for local time (shared/planttime's rule).
func (d *Dispatcher) plantTime(at time.Time) string {
	loc := d.plantZone
	if loc == nil {
		loc = time.UTC
	}
	return at.In(loc).Format("Jan 2 at 15:04 MST")
}

// HandleOrderReceipt processes a delivery confirmation from ShinGo Edge.
func (d *Dispatcher) HandleOrderReceipt(env *protocol.Envelope, p *protocol.OrderReceipt) {
	stationID := env.Src.Station
	d.dbg("delivery receipt: station=%s uuid=%s type=%s count=%d", stationID, p.OrderUUID, p.ReceiptType, p.FinalCount)

	order, ok := d.getOwnedOrder(env, p.OrderUUID)
	if !ok {
		return
	}
	if _, err := d.lifecycle.ConfirmReceipt(order, stationID, p.ReceiptType, p.FinalCount); err != nil {
		d.dbg("complete order %d: %v", order.ID, err)
		return
	}
}

// ╔═══════════════════════════════════════════════════════════════════════════╗
// ║  STUB — NEVER TESTED.                                                     ║
// ║                                                                           ║
// ║  Redirect is NOT an RDS feature. RDS exposes create, terminate, get,      ║
// ║  set-priority, set-label, add-blocks and mark-complete — there is no      ║
// ║  modify-destination call anywhere in its API (docs/rds-api-reference.md). ║
// ║  Core fakes one: PrepareRedirect TERMINATES the live vendor order         ║
// ║  (lifecycle_service.go → seerrds/adapter.go → POST /terminate) and then   ║
// ║  dispatchToFleet creates a brand new one.                                 ║
// ║                                                                           ║
// ║  MID-TRANSIT IT IS ALMOST CERTAINLY BROKEN. The re-issued plan is         ║
// ║  buildTransportPlan(ORIGINAL source, new dest) = [pickup@source,          ║
// ║  dropoff@newDest] (plan_simple.go). Once a robot has picked up, the bin   ║
// ║  is on the deck and the source slot is EMPTY — so the new order tells a   ║
// ║  loaded robot to go fetch a bin from a node that no longer has one.       ║
// ║                                                                           ║
// ║  The only coverage is TestRedirect_MidTransit, which runs against the     ║
// ║  SIMULATOR and asserts exactly one thing: that the bin CLAIM survived.    ║
// ║  It never checks the robot reaches the new destination and never inspects ║
// ║  the re-issued blocks. A green suite says nothing about this working.     ║
// ║                                                                           ║
// ║  Reachable only from the Edge manual-message page (diagnostics); the      ║
// ║  operator redirect route and Manager.RedirectOrder were deleted as dead.  ║
// ║                                                                           ║
// ║  BEFORE RELYING ON THIS: decide whether redirect is pre-dispatch only     ║
// ║  (coherent — nothing picked up yet, terminate+recreate is honest), and if ║
// ║  mid-transit is wanted, the re-issued plan must drop the pickup step and  ║
// ║  carry the already-held bin. Do not treat the passing test as evidence.   ║
// ╚═══════════════════════════════════════════════════════════════════════════╝
//
// HandleOrderRedirect processes a redirect request from ShinGo Edge.
func (d *Dispatcher) HandleOrderRedirect(env *protocol.Envelope, p *protocol.OrderRedirect) {
	d.dbg("redirect: uuid=%s new_dest=%s", p.OrderUUID, p.NewDeliveryNode)

	order, ok := d.getOwnedOrder(env, p.OrderUUID)
	if !ok {
		d.replies.SendError(env, p.OrderUUID, "not_found", "order not found or access denied")
		return
	}

	// THE CIRCUIT BREAKER. Redirect is only coherent BEFORE the job reaches the
	// fleet.
	//
	// Pre-dispatch, a redirect is an edit: nothing has been sent, no robot is
	// committed, no bin has moved, and changing delivery_node is just changing a
	// column before the plan is built from it. That case is fine and still works.
	//
	// After dispatch it is not an edit, it is a terminate-and-recreate against a
	// running robot, and the recreate is wrong: buildTransportPlan re-issues
	// [pickup@ORIGINAL source, dropoff@new dest], so a robot that has already
	// picked up is told to fetch a bin from a slot it already emptied. RDS has no
	// modify-destination call to do this properly with — see the box above.
	//
	// Refused rather than repaired, deliberately, and refused HERE rather than
	// deeper: PrepareRedirect's first act is to terminate the vendor order, so by
	// the time any lower layer could notice, the robot's job is already gone.
	// Repairing it means deciding what a redirect of a loaded robot should even
	// mean (drop the pickup and carry the held bin), and that is a design question
	// with no answer yet, not a missing line.
	//
	// invalid_state for the same reason the coordinated arm below uses it: Edge
	// treats that code as recoverable, so the operator sees a refusal and the Edge
	// mirror survives. Any other code terminalizes the Edge row.
	if !order.PreDispatch() {
		// A REPEAT OF A REDIRECT THAT HAPPENED answers as its first run did
		// (docket B11). The inbox row is written after the handler
		// (middleware.NewInboxDedup), so a redirect cut by a crash after its fleet
		// create is delivered again and meets the order it re-aimed: past
		// dispatch, bound for the node it asks for. It was refused here, the
		// station told invalid_state for a redirect that happened. A live order
		// bound for the asked node is sent the ack dispatchToFleet sends, naming
		// the source as PrepareRedirect resolves it; its dispatch told the station
		// its status from the write. An order that has ended is refused, as
		// before. Pinned by TestRunTwice_Redirect.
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

	// A COORDINATED ORDER CANNOT BE REDIRECTED, and this is not a lane rule.
	// PrepareRedirect below is destructive — it rewrites the destination and drops
	// the old slot's hold — and what follows it is dispatchToFleetCore, which builds
	// a two-block transport from the source/delivery COLUMNS. An Edge-authored step
	// plan does not survive that trip whether or not a lane is involved; its waits,
	// its intermediate legs and its ordering are simply not read.
	//
	// With gating on it also destroys the plan on disk: a lane-slot destination
	// takes the store valve, which overwrites steps_json with [pickup, wait@gate,
	// dropoff]. The order's own station wait becomes a gate wait and its
	// choreography is gone.
	//
	// Refusing rather than guarding the valve is deliberate. A !Coordinated guard on
	// the valve alone would make this fall through to UNGATED dispatch — a robot
	// entering a gated lane with no gate at all, which is the failure the
	// gate exists to prevent. That trades a plan bug for a lane-safety bug.
	//
	// Refused HERE and not at Edge's API because whether a destination is a gated
	// lane is Core's configuration; asking Edge to know it would put one decision in
	// two places. invalid_state for the same reason the release fence uses it: Edge
	// treats that code as recoverable and any other code terminalizes the Edge row.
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

	// MAY THIS MOVE HAPPEN NOW. A redirect points a live order at a node it was
	// never admitted for, so its original admission answers nothing about the new
	// destination — and this path went straight from "the operator typed a node"
	// to the fleet. Redirect a bin into a lane slot and a robot entered a corridor
	// nothing had asked about.
	//
	// EntryHeldBin: a redirected order is in flight, so it holds its bin and never
	// called the finder for it. Same caller shape as the scanner's held-bin path.
	//
	// The park is safe here BECAUSE the order is pre-dispatch (the gate above):
	// it parks in `queued` under the lane's cause, still holding its bin, and the
	// scanner's held-bin path re-asks this question on every lane-clearing event.
	// The redirect is not lost, it waits — the only honest answer available, since
	// PrepareRedirect has already rewritten the destination.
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
	if lifecycleErr := d.lifecycle.ApplyIngestManifest(p); lifecycleErr != nil {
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
// lane slot. A read error is returned, never swallowed — a caller that cannot
// tell whether a node is in a lane must fail closed, not assume it is not.
//
// Exported for the callers that must answer this question WITHOUT admission,
// because they create no Core order and so have nothing to park, nothing to
// release, and nothing to wake: the manual robot-move command
// (www/handlers_robots.go) and the cleaning mission's points check
// (engine.CleaningPointProblems, at save, in the cleaning tick, and on the
// Cleaning tab). Their rule is geometry rather than state — a lane point is
// refused outright — and that rule needs the lane fact and nothing else. Any
// caller that has an order should be asking admission instead.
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
