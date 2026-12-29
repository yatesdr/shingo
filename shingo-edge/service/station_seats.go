package service

import (
	"fmt"
	"log"

	"shingoedge/store/processes"
)

// DeriveSeats is DeriveSeatsMade for a write that changes no claim (a station
// save that frees a slot the claims name, boot's pass): the seats it makes are
// told to the engine as it ends, an error part way included (tellSeatsMade),
// which asks Core's seat repair about each at once.
// PIN: TestSeatRepair_EveryDoorThatMakesASeatAsksForIt, TestSeatRepair_ASeatMadeBeforeTheFirstAckAsksOnIt
func (s *StationService) DeriveSeats(processID int64) error {
	made, err := s.DeriveSeatsMade(processID)
	s.tellSeatsMade(made)
	return err
}

// DeriveSeatsMade makes processID's seats whole (processes.SeatWork): a row, a
// derived seat on no screen, for every node a live claim of a live style names
// as its own or its pair, and a retire for each derived seat no such claim
// names that holds no cart and no pile. It returns the seats it made, each
// committed with its row, an error part way included, and tells nobody (engine
// deriveSeats holds them for the claims report). A node another process holds
// as a person's position gets no seat, with a line naming both (one slot, one
// process; a loader window aside); a seat holds no slot against another
// process's save (processes.LivePositionsOfOtherProcesses). A sequential
// pair's side starts dark (processes.InsertSeat). One statement when whole.
// PIN: TestLanding_AtAClaimOnlyPairedNode, TestSeat_AnotherProcessesSaveIsNotRefused
// PIN: TestSeat_ASequentialSideStartsDark, TestSeat_ARetireWaitsForTheCart
// PIN: TestSeat_ASaveThatReleasesASlotSeatsTheClaimsWaitingOnIt, TestBoot_EverySeatIsOnTheWatchList
func (s *StationService) DeriveSeatsMade(processID int64) (made []int64, err error) {
	missing, retire, err := processes.SeatWork(s.db.DB, processID)
	if err != nil {
		return nil, fmt.Errorf("seat work of process %d: %w", processID, err)
	}
	var otherHolders map[string]string
	for _, place := range missing {
		if otherHolders == nil {
			if otherHolders, err = s.livePositionsOfOtherProcesses(processID); err != nil {
				return made, err
			}
		}
		if other, held := otherHolders[place.Name]; held && !s.LoaderHolds(place.Name) {
			log.Printf("seats: process %d's claims name %s, a position of process %s: one slot, one "+
				"process, so it gets no seat here and a cart landing there binds at %s's row",
				processID, place.Name, other, other)
			continue
		}
		id, err := processes.InsertSeat(s.db.DB, processID, place.Name, true, place.Sequential)
		if err != nil {
			return made, fmt.Errorf("seat %s of process %d: %w", place.Name, processID, err)
		}
		made = append(made, id)
		// The watch list names every seat, and a derived row moves no
		// generation the bin lists are keyed on (a retire moves the node
		// generation): drop them, for the next read to rebuild.
		s.InvalidateBinNodes()
	}
	for _, id := range retire {
		if err := s.retireNode(id); err != nil {
			return made, fmt.Errorf("retire seat %d of process %d: %w", id, processID, err)
		}
	}
	return made, nil
}

// DeriveAllSeats is DeriveSeats for every live process: boot's pass, so a seat
// the claims named before this build, or across a save that failed its
// derivation, has its row from the start. A process that fails is logged and
// the rest still run.
func (s *StationService) DeriveAllSeats() {
	list, err := s.db.ListProcesses()
	if err != nil {
		log.Printf("seats: list processes: %v", err)
		return
	}
	for i := range list {
		if err := s.DeriveSeats(list[i].ID); err != nil {
			log.Printf("seats: %v", err)
		}
	}
}

// retireNode retires a process node through the engine's retirer when one is
// wired (closing its demand episodes and taking its piles), else the plain
// store retire, as the save's removal pass does.
func (s *StationService) retireNode(id int64) error {
	if s.nodeRetirer != nil {
		return s.nodeRetirer(id)
	}
	return s.db.DeleteProcessNode(id)
}
