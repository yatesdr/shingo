package store

import "shingoedge/store/processes"

// ListProcessPayloads returns the stored half of a process's part set — the
// rows an engineer typed and a station's new parts — in payload-code order.
func (db *DB) ListProcessPayloads(processID int64) ([]string, error) {
	return processes.ListProcessPayloads(db.DB, processID)
}

// ReplaceProcessPayloads sets the stored half to this list, blanks and
// duplicates dropped. It is not one transaction: a write that fails part way
// leaves the set partly written (processes.ReplaceProcessPayloads).
func (db *DB) ReplaceProcessPayloads(processID int64, codes []string) error {
	return processes.ReplaceProcessPayloads(db.DB, processID, codes)
}

// ProcessPalette is the offer list: the stored rows unioned with every payload
// the process's live claims already name.
func (db *DB) ProcessPalette(processID int64) ([]string, error) {
	return processes.ProcessPalette(db.DB, processID)
}
