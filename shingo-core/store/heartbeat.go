package store

// Delegate file: production-heartbeat persistence lives in store/heartbeat/.
// Preserves the *store.DB method surface for the log page's pulse (messaging)
// and the read service (service/heartbeat_service.go).

import (
	"time"

	"shingocore/store/heartbeat"
)

func (db *DB) ListCellPartEvents(cellID string, since, until time.Time) ([]heartbeat.PartEvent, error) {
	return heartbeat.ListEvents(db.DB, cellID, since, until)
}

// StoredLogTicks is the ticks that count among the rows ids of era a page of
// station's log stored (heartbeat.StoredTicks).
func (db *DB) StoredLogTicks(station string, era int64, ids []int64) ([]heartbeat.PartEvent, error) {
	return heartbeat.StoredTicks(db.DB, station, era, ids)
}
