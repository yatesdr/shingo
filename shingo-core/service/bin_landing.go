package service

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"shingo/protocol"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/orders"
	"shingocore/store/plantclaims"
)

// bin_landing.go: the cart word. One function (sendCartWord) tells the Edges
// that a carrier came to rest at a node a station binds at, or left one, and
// every Core writer that moves a bin at a seat calls it in the transaction
// that moves the bin, or is named with its reason. A drop the Edge never hears
// of leaves the seat empty with a carrier on it, and a bind that arrives after
// ticks writes Core's arrival count over them; a departure it never hears of
// leaves the seat charging a carrier that has gone.
// PIN: TestArch_EveryArrivalWriterAnnouncesOrIsNamed

// cartWord is what one mover of bins.node_id tells the Edges, from what its own
// statement returned; a mover fills what it did. placed is a carrier that came
// to rest, by order (0 for none); left is carriers that left a node, told as
// actor; lift is a robot's lift.
type cartWord struct {
	placed *store.Placed
	order  int64
	left   []store.Left
	actor  string
	lift   *liftWord
}

// liftWord is a robot's lift: what its UPDATE left (bins.Lift), the notice that
// addresses it, and the time the pickup carries.
type liftWord struct {
	binID      int64
	lift       bins.Lift
	notice     PickupNotice
	pickedUpAt time.Time
}

// sendCartWord is the one sender of the cart word, written on tx, the mover's
// own transaction, so the word commits with the move or not at all:
//   - placed: its landing (announceLanding), then, at a seat, the Released of
//     the node for each record the placement evicted (Placed.Evicted), stamped
//     with the placement's stamp: after the ghost's landing, before any return;
//   - left: the Released of each node left (sendReleased);
//   - lift: the pickup, by place and by order (sendPickup).
//
// PIN: TestArch_EveryArrivalWriterAnnouncesOrIsNamed (every mover reaches it)
// PIN: TestGhostEviction_TellsTheNodeTheGhostLeft
func (s *BinService) sendCartWord(tx *sql.Tx, w cartWord) error {
	if p := w.placed; p != nil {
		if err := s.announceLanding(tx, *p, w.order); err != nil {
			return err
		}
		if !p.NotASeat {
			for _, ghost := range p.Evicted {
				l := store.Left{BinID: ghost, NodeName: p.NodeName, PlacedSeq: p.PlacedSeq}
				if err := s.sendReleased(tx, l, protocol.ActorCoreLifecycle); err != nil {
					return err
				}
			}
		}
	}
	for _, l := range w.left {
		if err := s.sendReleased(tx, l, w.actor); err != nil {
			return err
		}
	}
	if w.lift != nil {
		return s.sendPickup(tx, *w.lift)
	}
	return nil
}

// sendReleased writes one Released: carrier l.BinID left l.NodeName, carrying
// the stamp of the statement that moved it (protocol.UOPAdjustment.PlacedSeq),
// broadcast. The Edge whose seat there still holds the carrier, bound at a stamp
// not newer, clears it (the Edge's processes.LeaveSeat); every
// other Edge drops it. A node judged not a seat is not told. With no announce
// topic wired it logs and tells nobody. Cost: one outbox row.
// PIN: TestMoveByHand_AReleasedThatCannotBeWrittenRefusesTheMove, TestRetire_AtASeatTellsTheNodeItLeft
func (s *BinService) sendReleased(tx *sql.Tx, l store.Left, actor string) error {
	if l.NotASeat || l.NodeName == "" {
		return nil
	}
	if s.manifest == nil || !s.manifest.announce.Wired() {
		log.Printf("bin_move: bin %d moved off %s with no announce topic wired — "+
			"the station modelling that node keeps counting it", l.BinID, l.NodeName)
		return nil
	}
	if err := s.manifest.announce.SendTo(tx, protocol.SubjectUOPAdjustment, protocol.StationBroadcast, &protocol.UOPAdjustment{
		BinID:        l.BinID,
		CoreNodeName: l.NodeName,
		Released:     true,
		PlacedSeq:    l.PlacedSeq,
		Actor:        actor,
	}); err != nil {
		return fmt.Errorf("release bin %d from %s: %w", l.BinID, l.NodeName, err)
	}
	return nil
}

// sendPickup writes the lift's pickup, one copy per station pickupStations
// names, each carrying Epoch, PickedUpAt and the lift's stamp. With no
// announce topic wired it sends nothing. Cost: +0 statements (the address
// rides the lift's UPDATE, bins.Lift.From); one outbox row per station.
func (s *BinService) sendPickup(tx *sql.Tx, w liftWord) error {
	if s.manifest == nil || !s.manifest.announce.Wired() {
		return nil
	}
	n := w.notice
	sts, lastArm := pickupStations(w.lift, n.Station)
	if lastArm && len(sts) > 0 {
		log.Printf("bin_landing: last arm (pickup) — bin %d lifted off a seat no station claims, by no "+
			"order station; sent to %d Edge(s)", w.binID, len(sts))
	}
	for _, st := range sts {
		if err := s.manifest.announce.SendTo(tx, protocol.SubjectBinPickedUp, st.StationID, &protocol.BinPickedUp{
			OrderUUID:  n.OrderUUID,
			BinID:      w.binID,
			Location:   n.Location,
			PickedUpAt: w.pickedUpAt,
			Epoch:      w.lift.Epoch,
			PlacedSeq:  w.lift.PlacedSeq,
		}); err != nil {
			return fmt.Errorf("pickup notice bin %d to %s: %w", w.binID, st.StationID, err)
		}
	}
	return nil
}

// pickupStations is where a lift's pickup goes, by place and by order: the
// stations the correction's rule names for the seat the carrier left
// (lifecycleStations on bins.Lift.From: each claimant, or with none the last
// arm), and the lifting order's station beside them, which stands in for the
// last arm as an order's station does for a landing. A lift that left no seat,
// or a retry that moved nothing, tells the order's station alone; "" is none.
// lastArm says the stations are the last arm's.
// PIN: TestLift_ThePickupReachesEveryStationClaimingTheSeat
func pickupStations(l bins.Lift, orderStation string) (sts []plantclaims.AddressedStation, lastArm bool) {
	from := l.From
	if !l.Moved {
		from = bins.LifecycleAddress{NotASeat: true}
	}
	if orderStation == "" {
		return lifecycleStations(from)
	}
	sts, _ = lifecycleStations(bins.LifecycleAddress{NotASeat: from.NotASeat, Claiming: from.Claiming})
	for _, st := range sts {
		if st.StationID == orderStation {
			return sts, false
		}
	}
	return append(sts, plantclaims.AddressedStation{StationID: orderStation}), false
}

// leftHook is the cart word as a departure hook, for a store writer that owns
// its transaction (bins.Retire), told as actor.
func (s *BinService) leftHook(actor string) store.OnLeft {
	return func(tx *sql.Tx, l store.Left) error {
		return s.sendCartWord(tx, cartWord{left: []store.Left{l}, actor: actor})
	}
}

// announceLanding writes the landing for placement p, made by orderID (0 when
// no order made it), on tx, the transaction that moved the bin, so the row
// commits with the move or not at all. Where it goes:
//   - a place no station binds at (p.NotASeat: synthetic, STOR, a lane
//     slot, or a group's child no station claims or publishes;
//     helpers.NodeNotASeatSQL): not sent. A group's child a station does
//     claim or publish (a loader window or home in a group) is a seat, and
//     takes the arms below;
//   - else the stations whose processes claim the node in the mirror (its own
//     position or a paired one, or a position the process publishes: a loader
//     window or home, an FG drain; plantclaims.ClaimingStationsSQL): exactly
//     one → to it;
//   - several, and the order's station is one of them → to it; several and
//     it is not → not sent (a guess binds a carrier at the wrong Edge);
//   - none, and the order has a station → the order's station
//     (materialStation's spelling);
//   - none, and no order station (an admin move onto a seat no Edge
//     publishes) → THE LAST ARM: the plant's only Edge, or every Edge when
//     there are several, each addressed; an Edge that does not model the node
//     drops it (HandleBinLanded). Logged per landing ("bin_landing: last
//     arm"), which soakstat counts.
//
// A message wasted on the last arm is cheaper than a seat that never binds.
// Every Edge at the floor (protocol.FloorEdge) binds a landing, so no
// registered schema version is read. Cost: one statement (the address read)
// and one outbox row per Edge addressed, at a seat only; the count,
// generation, part and stamp come back from the move's own UPDATE
// (helpers.ArrivalReturningSQL).
// PIN: TestPinH2_AFinalDropAtAClaimedSeatEnqueuesOneLandingToTheClaimingStation
// PIN: TestPinD19_EveryEdgeOnTheLastArmGetsTheLanding
func (s *BinService) announceLanding(tx *sql.Tx, p store.Placed, orderID int64) error {
	if p.NotASeat || p.NodeName == "" {
		return nil
	}
	if s.manifest == nil || !s.manifest.announce.Wired() {
		log.Printf("bin_landing: bin %d placed at %s with no announce topic wired — "+
			"the station binding there is not told", p.BinID, p.NodeName)
		return nil
	}
	addr, err := s.db.ResolveLandingAddress(tx, p.NodeName, orderID)
	if err != nil {
		return fmt.Errorf("landing bin %d at %s: %w", p.BinID, p.NodeName, err)
	}
	sts := landingStations(addr)
	if len(addr.Plant) > 0 && len(sts) > 0 {
		log.Printf("bin_landing: last arm — bin %d at %s: no station claims it and no order station; "+
			"sent to %d Edge(s)", p.BinID, p.NodeName, len(sts))
	}
	for _, st := range sts {
		if err := s.sendLanding(tx, st, p, addr.OrderUUID, nil); err != nil {
			return err
		}
	}
	return nil
}

// sendLanding writes one Edge's landing. repair is what the seat a seat
// repair answers held (Reseat), nil on every other landing.
func (s *BinService) sendLanding(tx *sql.Tx, st plantclaims.AddressedStation, p store.Placed,
	orderUUID string, repair *protocol.SeatSaw) error {
	if err := s.manifest.announce.SendTo(tx, protocol.SubjectBinLanded, st.StationID, &protocol.BinLanded{
		BinID:        p.BinID,
		CoreNodeName: p.NodeName,
		Count:        p.Count,
		Epoch:        p.Epoch,
		PayloadCode:  p.PayloadCode,
		PayloadKnown: p.PayloadCode != "",
		OrderUUID:    orderUUID,
		PlacedSeq:    p.PlacedSeq,
		Repair:       repair,
	}); err != nil {
		return fmt.Errorf("landing bin %d at %s: %w", p.BinID, p.NodeName, err)
	}
	return nil
}

// landingStations picks the stations a landing goes to: one; or, on the last
// arm, every Edge (addr.Plant, which the read fills only when no station
// claims the node and the order has none); or none.
func landingStations(addr plantclaims.LandingAddress) []plantclaims.AddressedStation {
	if len(addr.Claiming) == 1 {
		return addr.Claiming[:1]
	}
	if addr.Order.StationID == "" {
		// Several claim it and no order station decides: nobody (a guess). None
		// claims it: the last arm, whose Edges the read already filled.
		if len(addr.Claiming) > 1 {
			return nil
		}
		return addr.Plant
	}
	if len(addr.Claiming) > 1 {
		// Two stations claiming one node is a double claim the mirror held
		// before one node, one station (a report naming another station's node
		// is refused there, plantclaims.ReplaceProcessFromStation), kept and
		// flagged on the Edges page. The order's station decides only when it
		// is one of them; otherwise nobody is told rather than a guess.
		// PIN: TestLandingStations_SeveralClaimants
		for _, c := range addr.Claiming {
			if c.StationID == addr.Order.StationID {
				return []plantclaims.AddressedStation{c}
			}
		}
		return nil
	}
	return []plantclaims.AddressedStation{addr.Order}
}

// announceLifecycle writes a lifecycle announcement (a generation bump's, a
// count's) on tx, addressed from what the bump's or count's own UPDATE read
// (bins.LifecycleAddressSQL) by the landing's rule for a placement with no
// order, with one difference:
//   - not a seat (storage, synthetic, a lane slot, a group's child no
//     station claims or publishes): not sent;
//   - exactly one station claims the node (a claim or a position): to it;
//   - several claim it: to each, as Core's own (ActorCoreLifecycle), whoever
//     declared it. A landing needs one addressee because it binds; a
//     correction goes to everyone who could hold the bin, and from Core's
//     actor the Edge binds no empty seat and leaves a held pile where it is,
//     where a person's would bind the second Edge to the same bin;
//   - none claims it: the last arm, every registered Edge, each addressed;
//     logged per announcement ("bin_landing: last arm").
//
// Each station addressed gets its own copy (stand): the one to the station
// whose log the count was declared at names that row (LogEra, LogID), where
// the Edge applies it (countAtRow), with no stream fence; any other is fenced
// at its station's stream (countStand.fenceFor). Cost: +0 statements; one
// outbox row per station addressed.
// PIN: TestLifecycleAnnounce_EveryCorrectionAtATwoClaimSeat
// PIN: TestScenario_TwoClaimants_DoubleCountPath
// PIN: TestAnnouncement_EveryCountMadeAtCoreNamesItsDeclarationsRow
func announceLifecycle(ann EpochAnnounce, tx *sql.Tx, addr bins.LifecycleAddress, what string, adj *protocol.UOPAdjustment, stand countStand) error {
	sts, lastArm := lifecycleStations(addr)
	if lastArm && len(sts) > 0 {
		log.Printf("bin_landing: last arm (%s) — bin %d at %s: no station claims it and no order; "+
			"sent to %d Edge(s)", what, adj.BinID, adj.CoreNodeName, len(sts))
	}
	several := !lastArm && len(sts) > 1
	for _, st := range sts {
		a := *adj
		if several {
			a.Actor = protocol.ActorCoreLifecycle
		}
		if row := stand.at(st.StationID); row != nil {
			a.LogEra, a.LogID = row.Era, row.ID
		}
		f := stand.fenceFor(st.StationID)
		a.AsOfNet, a.AsOfSeq, a.AsOfStation = f.net, f.seq, f.station
		if err := ann.SendTo(tx, protocol.SubjectUOPAdjustment, st.StationID, &a); err != nil {
			return err
		}
	}
	return nil
}

// lifecycleStations is the stations a correction for addr goes to, and whether
// they are the last arm's: every claimant where several claim the seat, else
// landingStations' answer for a placement with no order.
func lifecycleStations(addr bins.LifecycleAddress) ([]plantclaims.AddressedStation, bool) {
	if addr.NotASeat {
		return nil, false
	}
	la := plantclaims.LandingAddress{Claiming: addressed(addr.Claiming)}
	if len(la.Claiming) == 0 {
		la.Plant = addressed(addr.Plant)
	}
	if len(la.Claiming) > 1 {
		return la.Claiming, false
	}
	return landingStations(la), len(la.Claiming) == 0
}

func addressed(stations []string) []plantclaims.AddressedStation {
	out := make([]plantclaims.AddressedStation, 0, len(stations))
	for _, st := range stations {
		out = append(out, plantclaims.AddressedStation{StationID: st})
	}
	return out
}

// LandingHook is the cart word as a placement hook for the store-level writers
// that own their transaction (store.ApplyMultiBinArrival,
// RepairConfirmedOrderCompletion, bins.CreateAt): each calls it per bin in its
// transaction.
func (s *BinService) LandingHook(orderID int64) store.OnPlaced {
	return func(tx *sql.Tx, p store.Placed) error {
		return s.sendCartWord(tx, cartWord{placed: &p, order: orderID})
	}
}

// ApplyMultiBinArrival settles a multi-bin order's bins (store.ApplyMultiBinArrival)
// and announces each one that came to rest at a seat, in the settle's
// transaction.
func (s *BinService) ApplyMultiBinArrival(placedByOrder int64, instructions []orders.BinArrivalInstruction) ([]int64, error) {
	return s.db.ApplyMultiBinArrival(placedByOrder, instructions, s.LandingHook(placedByOrder))
}

// ErrReseatUnknownNode is a reseat asked of a name Core has no node for: not an
// empty node (an unknown name is never an empty), so nothing is announced and
// the asking station keeps its seat as it is.
var ErrReseatUnknownNode = errors.New("no node by that name")

// Reseated is what a reseat found at the node (Reseat).
type Reseated struct {
	// Landed: a cart stands at the node and the landing's rule addresses it to
	// the asker; its landing was written, unless the seat held it closed.
	Landed bool
	// BinID is the cart standing at the node, 0 for none.
	BinID int64
	// NotYours: a cart stands at the node and the landing's rule addresses it
	// to another station, or to none (several claim the node): nothing was
	// sent.
	NotYours bool
	// PlacedSeq is a seat repair's stamp: that of the placement that put the
	// node in the state found (store.NodePlacedAt), the cart at it or none, 0
	// where the node has no such placement or where NotYours. The landing
	// carries it; the answer carries it for a leave.
	PlacedSeq int64
}

// Reseat answers station with the cart at node, sent through sendLanding only
// where the landing's rule addresses it (landingStations); elsewhere NotYours.
// The resident is read FOR UPDATE, so a move holding its row finishes first,
// and the landing rides this transaction: a concurrent move's landing precedes
// or follows it on the outbox. saw nil is the reseat (an Edge older than the
// seat repair): a fresh stamp and a placement naming the node twice, its
// stations locked before the resident's row (store.LockMovesTx). With saw (the
// seat repair) it draws nothing: the landing carries the stamp of the placement
// that made the state found (placedInState) and names saw (BinLanded.Repair); a
// seat holding the cart closed (heldClosed) is sent nothing.
// PIN: TestReseat_ReAnnouncesTheCarrierToTheAsker, TestReseat_DoesNotReadACartALiftIsMoving, TestReseat_ASharedNodeAnswersNotYours
// PIN: TestSeatRepair_TheLandingCarriesThePlacementsStampAndNamesWhatTheSeatSaw, TestReseat_ALandingInFlightComesFirst, TestResident_TheFeedAndReseatNameTheSameCarrier
func (s *BinService) Reseat(station, node string, saw *protocol.SeatSaw) (Reseated, error) {
	n, err := s.db.GetNodeByDotName(node)
	switch {
	case errors.Is(err, sql.ErrNoRows), err == nil && n == nil:
		return Reseated{}, fmt.Errorf("reseat %s: %w", node, ErrReseatUnknownNode)
	case err != nil:
		return Reseated{}, fmt.Errorf("reseat %s: read the node: %w", node, err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Reseated{}, fmt.Errorf("reseat %s: %w", node, err)
	}
	defer func() { _ = tx.Rollback() }()
	var moves *store.Moves
	if saw == nil {
		if moves, err = store.LockMovesTx(tx, store.MoveIntent{To: n.ID}); err != nil {
			return Reseated{}, fmt.Errorf("reseat %s: %w", node, err)
		}
	}
	p := store.Placed{NodeName: node}
	err = tx.QueryRow(`SELECT b.id, b.uop_remaining, b.delta_epoch, b.payload_code
		FROM bins b WHERE b.node_id = $1 AND `+bins.ResidentFirstSQL+` LIMIT 1 FOR UPDATE OF b`, n.ID).
		Scan(&p.BinID, &p.Count, &p.Epoch, &p.PayloadCode)
	if errors.Is(err, sql.ErrNoRows) {
		if saw == nil {
			return Reseated{}, nil
		}
		seq, err := placedInState(tx, n.ID, 0)
		return Reseated{PlacedSeq: seq}, err
	}
	if err != nil {
		return Reseated{}, fmt.Errorf("reseat %s: read the carrier: %w", node, err)
	}
	addr, err := s.db.ResolveLandingAddress(tx, node, 0)
	if err != nil {
		return Reseated{}, fmt.Errorf("reseat %s: the landing's address: %w", node, err)
	}
	if !slices.ContainsFunc(landingStations(addr), func(st plantclaims.AddressedStation) bool {
		return st.StationID == station
	}) {
		return Reseated{BinID: p.BinID, NotYours: true}, nil
	}
	if saw != nil {
		if p.PlacedSeq, err = placedInState(tx, n.ID, p.BinID); err != nil {
			return Reseated{}, fmt.Errorf("reseat %s: %w", node, err)
		}
	}
	if saw != nil {
		// A seat holding it closed is sent nothing: a landing would open a
		// cart its RELEASE closed.
		closed, err := heldClosed(tx, station, node, n.ID, p.BinID, saw)
		if err != nil {
			return Reseated{}, fmt.Errorf("reseat %s: %w", node, err)
		}
		if closed {
			return Reseated{Landed: true, BinID: p.BinID, PlacedSeq: p.PlacedSeq}, nil
		}
	}
	if s.manifest == nil || !s.manifest.announce.Wired() {
		return Reseated{}, fmt.Errorf("reseat %s: no announce topic wired, the carrier cannot be announced", node)
	}
	if saw == nil {
		if err := tx.QueryRow(`SELECT nextval('bin_placement_seq')`).Scan(&p.PlacedSeq); err != nil {
			return Reseated{}, fmt.Errorf("reseat %s: draw a placement stamp: %w", node, err)
		}
		if err := store.WritePlacementTx(tx, moves, store.Placement{Seq: p.PlacedSeq, BinID: p.BinID,
			Source: store.PlacedByReseat, From: n.ID, To: n.ID}); err != nil {
			return Reseated{}, fmt.Errorf("reseat %s: %w", node, err)
		}
	}
	if err := s.sendLanding(tx, plantclaims.AddressedStation{StationID: station}, p, "", saw); err != nil {
		return Reseated{}, err
	}
	if err := tx.Commit(); err != nil {
		return Reseated{}, fmt.Errorf("reseat %s: %w", node, err)
	}
	return Reseated{Landed: true, BinID: p.BinID, PlacedSeq: p.PlacedSeq}, nil
}

// heldClosed reports whether the asking seat holds binID, the cart at node,
// closed. For a station Core has held a live era for it is Core's copy's
// answer (store.HoldsClosed), whatever the ask saw, and whatever the last
// heartbeat carried (a log Edge's names no log while it boots); for one on the
// old stream (store.OnOldStream: an older Edge, which has no log) it is the
// ask's (saw).
// PIN: TestSeatRepair_TheClosedCartIsReadFromTheStationsLog
func heldClosed(tx *sql.Tx, station, node string, nodeID, binID int64, saw *protocol.SeatSaw) (bool, error) {
	old, err := store.OnOldStream(tx, station)
	if err != nil {
		return false, err
	}
	if old {
		return saw.BinID == 0 && saw.ClosedBinID == binID, nil
	}
	return store.HoldsClosed(tx, station, node, nodeID, binID)
}

// placedInState is the stamp of the placement that put node in the state a
// seat repair found, binID standing there (0: none): the node's latest
// placement (store.NodePlacedAt) when it left that cart there, or left the
// node empty for none; 0 otherwise, a state no placement made (a cart set
// down or taken off by a writer exempt from placements). Never a fresh draw.
// PIN: TestSeatRepair_TheLandingCarriesThePlacementsStampAndNamesWhatTheSeatSaw
func placedInState(tx *sql.Tx, node, binID int64) (int64, error) {
	at, err := store.NodePlacedAt(tx, node)
	if err != nil {
		return 0, fmt.Errorf("the node's latest placement: %w", err)
	}
	if at.BinID != binID {
		return 0, nil
	}
	return at.Seq, nil
}
