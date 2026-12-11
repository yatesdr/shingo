package service

import (
	"database/sql"
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/orders"
	"shingocore/store/plantclaims"
)

// bin_landing.go: the landing. One verb announces that a carrier came to rest
// at a node a station binds at, and every Core writer that puts a bin at a
// node calls it in the transaction that moves the bin, or is named with its
// reason. A drop the Edge never hears of leaves the seat empty with a carrier
// on it, and a bind that arrives after ticks writes Core's arrival count over
// them.
// PIN: TestArch_EveryArrivalWriterAnnouncesOrIsNamed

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
		if err := s.sendLanding(tx, st, p, addr.OrderUUID); err != nil {
			return err
		}
	}
	return nil
}

// sendLanding writes one Edge's landing.
func (s *BinService) sendLanding(tx *sql.Tx, st plantclaims.AddressedStation, p store.Placed,
	orderUUID string) error {
	if err := s.manifest.announce.SendTo(tx, protocol.SubjectBinLanded, st.StationID, &protocol.BinLanded{
		BinID:        p.BinID,
		CoreNodeName: p.NodeName,
		Count:        p.Count,
		Epoch:        p.Epoch,
		PayloadCode:  p.PayloadCode,
		PayloadKnown: p.PayloadCode != "",
		OrderUUID:    orderUUID,
		PlacedSeq:    p.PlacedSeq,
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
		// Two stations claiming one node is flagged on the Edges page and refused
		// nowhere. The order's station decides only when it is one of them;
		// otherwise nobody is told rather than a guess.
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
// Each station addressed gets its own copy, fenced at its own stream
// (cursorFences for a count, newGenerationFence for a reset), so a copy the
// station applies late is rebased onto the parts counted since rather than
// written over them (the Edge's fencedCount). Cost: +0 statements; one outbox
// row per station addressed.
// PIN: TestLifecycleAnnounce_EveryCorrectionAtATwoClaimSeat
// PIN: TestScenario_TwoClaimants_DoubleCountPath
func announceLifecycle(ann EpochAnnounce, tx *sql.Tx, addr bins.LifecycleAddress, what string, adj *protocol.UOPAdjustment, fence countFences) error {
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
		f := fence(st.StationID)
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

// LandingHook is the landing verb as a placement hook for the store-level
// writers that own their transaction (store.ApplyMultiBinArrival,
// RepairConfirmedOrderCompletion): each calls it per bin in its transaction.
func (s *BinService) LandingHook(orderID int64) store.OnPlaced {
	return func(tx *sql.Tx, p store.Placed) error {
		return s.announceLanding(tx, p, orderID)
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

// Reseat re-announces, to station alone, the carrier standing at node through
// the landing verb (protocol.AskReseat): a transit.bin_landed carrying the
// carrier's count, generation and part as Core holds them and a fresh
// placement stamp, read and written in one transaction. landed is false when
// no carrier stands there, and nothing is sent. node is the name as the
// station asked it (a dot name for a group's child), the one it binds by. Core
// binds nothing: the seat's placed_seq guard takes a newer stamp, and the same
// carrier at an equal or newer generation keeps the seat's own count
// (processes.BindLanding). The resident is the newest non-retired bin there.
// PIN: TestReseat_ReAnnouncesTheCarrierToTheAsker
func (s *BinService) Reseat(station, node string) (landed bool, err error) {
	n, err := s.db.GetNodeByDotName(node)
	if err != nil || n == nil {
		return false, fmt.Errorf("reseat %s: %w", node, ErrReseatUnknownNode)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, fmt.Errorf("reseat %s: %w", node, err)
	}
	defer func() { _ = tx.Rollback() }()
	p := store.Placed{NodeName: node}
	err = tx.QueryRow(`SELECT b.id, nextval('bin_placement_seq'), b.uop_remaining, b.delta_epoch, b.payload_code
		FROM bins b WHERE b.node_id = $1 AND b.status != 'retired' ORDER BY b.id DESC LIMIT 1`, n.ID).
		Scan(&p.BinID, &p.PlacedSeq, &p.Count, &p.Epoch, &p.PayloadCode)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reseat %s: read the carrier: %w", node, err)
	}
	if s.manifest == nil || !s.manifest.announce.Wired() {
		return false, fmt.Errorf("reseat %s: no announce topic wired, the carrier cannot be announced", node)
	}
	st := plantclaims.AddressedStation{StationID: station}
	if err := s.sendLanding(tx, st, p, ""); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("reseat %s: %w", node, err)
	}
	return true, nil
}
