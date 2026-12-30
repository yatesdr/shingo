package store

import (
	"database/sql"

	"shingoedge/store/counters"
	"shingoedge/store/processes"
)

// The counters of both kinds (store/counters/line_counters.go).

func (db *DB) CreateLineCounter(processID int64, label, plcName, tagName, tagName2 string) (int64, error) {
	return counters.CreateLineCounter(db.DB, processID, label, plcName, tagName, tagName2)
}

func (db *DB) GetLineCounter(id int64) (*counters.LineCounter, error) {
	return counters.GetLineCounter(db.DB, id)
}

func (db *DB) ListLineCounters(processID int64) ([]counters.LineCounter, error) {
	return counters.ListLineCounters(db.DB, processID)
}

func (db *DB) ListPolledLineCounters() ([]counters.LineCounter, error) {
	return counters.ListPolledLineCounters(db.DB)
}

func (db *DB) LineCounterByTag(plcName, tagName string) (*counters.LineCounter, error) {
	return counters.LineCounterByTag(db.DB, plcName, tagName)
}

// ProductionCounter is the process's production counter, nil for one that names
// none.
func (db *DB) ProductionCounter(processID int64) (*counters.LineCounter, error) {
	return counters.ProductionCounter(db.DB, processID)
}

// ListProductionCounters is every live process's production counter that names
// a tag: the cell catalog.
func (db *DB) ListProductionCounters() ([]counters.LineCounter, error) {
	return counters.ListProductionCounters(db.DB)
}

func (db *DB) RenameLineCounter(id int64, label string) error {
	return counters.RenameLineCounter(db.DB, id, label)
}

func (db *DB) RepointLineCounter(id int64, label, plcName, tagName, tagName2 string, managed, managed2 bool) error {
	return counters.RepointLineCounter(db.DB, id, label, plcName, tagName, tagName2, managed, managed2)
}

func (db *DB) SetLineCounterManaged(id int64, second, managed bool) error {
	return counters.SetLineCounterManaged(db.DB, id, second, managed)
}

// DeleteLineCounter deletes a station counter, unbinding its positions; the
// node generation moves when any position was unbound.
func (db *DB) DeleteLineCounter(id int64) error {
	unbound, err := counters.DeleteLineCounter(db.DB, id)
	if err == nil && unbound > 0 {
		processes.BumpNodeGeneration()
	}
	return err
}

// SetNodeLineCounter binds a position to a station counter (nil unbinds it);
// the node generation moves when the binding changed.
func (db *DB) SetNodeLineCounter(nodeID int64, counterID *int64) error {
	return db.SetNodeLineCounters([]counters.NodeCounter{{NodeID: nodeID, CounterID: counterID}})
}

// SetNodeLineCounters writes several bindings in one transaction: all of them
// or none. The node generation moves once when any binding changed.
func (db *DB) SetNodeLineCounters(bindings []counters.NodeCounter) error {
	changed := false
	err := db.Transaction(func(tx *sql.Tx) error {
		for _, b := range bindings {
			c, err := counters.SetNodeLineCounter(tx, b.NodeID, b.CounterID)
			if err != nil {
				return err
			}
			changed = changed || c
		}
		return nil
	})
	if err == nil && changed {
		processes.BumpNodeGeneration()
	}
	return err
}
