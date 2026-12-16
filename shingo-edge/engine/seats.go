package engine

// deriveSeats makes processID's seats whole
// (service.StationService.DeriveSeatsMade) after a write that may change what
// its claims name: the flow composer's save, a mint's, the style service's
// doors. The seats it makes wait for the process's claims report
// (awaitClaimsReport), so Core takes the claim before it answers their seat
// repair. The write it follows has committed, so a failure is a line, not the
// write's error: boot's pass and the next save derive again.
// PIN: TestLanding_AtAClaimOnlyPairedNode, TestSeatRepair_AClaimSavesSeatIsAskedBehindItsClaimsReport
func (e *Engine) deriveSeats(processID int64) {
	made, err := e.stationService.DeriveSeatsMade(processID)
	e.awaitClaimsReport(processID, made)
	if err != nil {
		e.logFn("seats: %v", err)
	}
}
