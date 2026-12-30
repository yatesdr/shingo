package store

import (
	"fmt"
	"time"

	"shingo/protocol/clock"
)

// RecordPLCCATIDObservation records that a process's PLC declared this part
// identity, and when: one row per (process, cat id). The monitor records every
// confirmed (debounced) value, matching or not (catidMonitor.onConfirmedCATID).
// It is evidence for a person (the health strip lists values no style holds)
// and feeds two decisions of the tick's attribution: whether the running
// style's set is proven, and after a start which part has stood since the last
// landing (landingReadBack). 0 and negative values are recorded as sent;
// readers filter them (isIdentity). Both times are the process clock's, as a
// changeover's are, since a start compares the two.
func (db *DB) RecordPLCCATIDObservation(processID int64, plcName, catid string) error {
	if processID <= 0 || catid == "" {
		return nil
	}
	_, err := db.Exec(`INSERT INTO plc_catid_observations (process_id, plc_name, catid, first_seen, last_seen)
		VALUES (?1, ?2, ?3, ?4, ?4)
		ON CONFLICT (process_id, catid) DO UPDATE SET
			plc_name     = excluded.plc_name,
			last_seen    = excluded.last_seen,
			observations = plc_catid_observations.observations + 1`,
		processID, plcName, catid, clock.Now().UTC().Format(time.DateTime))
	if err != nil {
		return fmt.Errorf("record plc catid observation (process=%d catid=%q): %w", processID, catid, err)
	}
	return nil
}

// PLCCATIDObservation is one (process, cat id) the plant has actually seen.
type PLCCATIDObservation struct {
	ProcessID    int64  `json:"process_id"`
	PLCName      string `json:"plc_name"`
	CATID        string `json:"catid"`
	FirstSeen    string `json:"first_seen"`
	LastSeen     string `json:"last_seen"`
	Observations int64  `json:"observations"`
}

// ListPLCCATIDObservationsForProcess returns one process's observations seen at
// or after since, most recently seen first.
func (db *DB) ListPLCCATIDObservationsForProcess(processID int64, since time.Time) ([]PLCCATIDObservation, error) {
	rows, err := db.Query(`SELECT process_id, plc_name, catid, first_seen, last_seen, observations
		FROM plc_catid_observations WHERE process_id = ? AND last_seen >= ?
		ORDER BY last_seen DESC, catid`, processID, since.UTC().Format("2006-01-02 15:04:05"))
	if err != nil {
		return nil, fmt.Errorf("list plc catid observations for process %d: %w", processID, err)
	}
	defer rows.Close()
	var out []PLCCATIDObservation
	for rows.Next() {
		var o PLCCATIDObservation
		if err := rows.Scan(&o.ProcessID, &o.PLCName, &o.CATID, &o.FirstSeen, &o.LastSeen, &o.Observations); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ListPLCCATIDObservations returns every observation, most recently seen first.
func (db *DB) ListPLCCATIDObservations() ([]PLCCATIDObservation, error) {
	rows, err := db.Query(`SELECT process_id, plc_name, catid, first_seen, last_seen, observations
		FROM plc_catid_observations ORDER BY last_seen DESC, process_id, catid`)
	if err != nil {
		return nil, fmt.Errorf("list plc catid observations: %w", err)
	}
	defer rows.Close()
	var out []PLCCATIDObservation
	for rows.Next() {
		var o PLCCATIDObservation
		if err := rows.Scan(&o.ProcessID, &o.PLCName, &o.CATID, &o.FirstSeen, &o.LastSeen, &o.Observations); err != nil {
			return nil, fmt.Errorf("scan plc catid observation: %w", err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}
