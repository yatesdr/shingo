package service

import (
	"database/sql"
	"fmt"
	"log"

	"shingo/protocol"

	"shingocore/store/bins"
)

// AnnounceLateDrawTx tells the station holding a bin that a late draw changed
// its count (uop.ManifestClearer): a window of the generation its last lift
// ended, applied after the cart landed at another seat, whose Edge bound the
// cart at its landing's count and would otherwise hold a count above Core's
// for the stay. The announcement has announceCount's shape: Core's count at
// the bin's current generation, fenced per station at its own cursor
// (cursorFences, net 0 at seq 0 with no cursor yet). It is addressed by
// announceLifecycle's rule and only at a seat, since a bin in the air or in
// storage is counted by no station, and reports whether it was, so the
// caller pushes the bins feed after its commit (two statements, late only).
// PIN: TestScenario_H_ALateDrawAtTheNextSeatReachesItsEdge
func (s *BinManifestService) AnnounceLateDrawTx(tx *sql.Tx, binID, epoch int64, count int) (bool, error) {
	dest, address := bins.ScanLifecycleAddress()
	var nodeName string
	if err := tx.QueryRow(`SELECT COALESCE((SELECT n.name FROM nodes n WHERE n.id = bins.node_id), ''), `+
		bins.LifecycleAddressSQL+` FROM bins WHERE id=$1`, binID).Scan(append([]any{&nodeName}, dest...)...); err != nil {
		return false, fmt.Errorf("late draw on bin %d: read its address: %w", binID, err)
	}
	addr := address()
	if nodeName == "" || addr.NotASeat {
		return false, nil
	}
	if !s.announce.Wired() {
		log.Printf("bin_manifest: a late draw on bin %d at %s with no announce topic wired — "+
			"the station keeps the count its landing carried", binID, nodeName)
		return true, nil
	}
	fences, err := cursorFences(tx, binID, epoch)
	if err != nil {
		return false, fmt.Errorf("late draw on bin %d: %w", binID, err)
	}
	sts, _ := lifecycleStations(addr)
	for _, st := range sts {
		f := fences(st.StationID)
		adj := &protocol.UOPAdjustment{
			BinID:        binID,
			CoreNodeName: nodeName,
			NewRemaining: count,
			Epoch:        epoch,
			Actor:        protocol.ActorCoreLifecycle,
			AsOfNet:      f.net,
			AsOfSeq:      f.seq,
			AsOfStation:  f.station,
		}
		if err := s.announce.SendTo(tx, protocol.SubjectUOPAdjustment, st.StationID, adj); err != nil {
			return false, fmt.Errorf("announce the late draw on bin %d: %w", binID, err)
		}
	}
	log.Printf("bin_manifest: a late draw on bin %d applied after it landed at %s: count %d at epoch %d sent to %d station(s)",
		binID, nodeName, count, epoch, len(sts))
	return true, nil
}
