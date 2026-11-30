// payloads.go — the process part set (process_payloads): which payloads a
// process's flows may put on a position. ProcessPalette says why the offer
// list is a union.

package processes

import (
	"sort"
	"strings"
)

// ListProcessPayloads is the STORED half of the part set — the rows an
// engineer typed, and the parts a station made new at its changeover picker
// (AddProcessPayload) — in payload-code order.
//
// The engineer's half alone, because it is the only half a write may touch. A
// screen that offers parts wants ProcessPalette below; this one is for the
// sheet that EDITS the list, which must show what it is about to replace and
// not a union it cannot write back.
func ListProcessPayloads(db DBTX, processID int64) ([]string, error) {
	rows, err := db.Query(`SELECT payload_code FROM process_payloads
		WHERE process_id = ? ORDER BY payload_code`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, err
		}
		out = append(out, code)
	}
	return out, rows.Err()
}

// ReplaceProcessPayloads sets the stored half to exactly this list, one
// request for the page's whole picker, as the routing set's PUT is. Blanks and
// duplicates are dropped (a code of "" is a nameless part every screen would
// offer). It deletes and inserts, not in a transaction: its one caller
// (store.DB.ReplaceProcessPayloads) passes the bare handle, so a write that
// fails part way leaves the set partly written. Nothing references a
// process_payloads row, so a part taken out stops being offered and the claims
// that run it are untouched, keeping it in the palette (ProcessPalette).
func ReplaceProcessPayloads(db DBTX, processID int64, codes []string) error {
	clean := make([]string, 0, len(codes))
	seen := map[string]bool{}
	for _, c := range codes {
		c = strings.TrimSpace(c)
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		clean = append(clean, c)
	}
	if _, err := db.Exec(`DELETE FROM process_payloads WHERE process_id = ?`, processID); err != nil {
		return err
	}
	for _, c := range clean {
		if _, err := db.Exec(`INSERT INTO process_payloads (process_id, payload_code) VALUES (?, ?)`,
			processID, c); err != nil {
			return err
		}
	}
	return nil
}

// AddProcessPayload puts one part on a process's stored part set, if the
// process still exists: the Edge runs SQLite with foreign keys off, so a row
// for a deleted process would be written and never read. A part already on the
// set is left as it is (INSERT OR IGNORE), so a replayed answer writes
// nothing. db is the transaction the part's catalog row is written in (engine
// applyPartCreate), so the part is in the catalog and on the set together.
func AddProcessPayload(db DBTX, processID int64, code string) error {
	_, err := db.Exec(`INSERT OR IGNORE INTO process_payloads (process_id, payload_code)
		SELECT ?, ? WHERE EXISTS (SELECT 1 FROM processes WHERE id = ?`+liveProcessRow+`)`, processID, code, processID)
	return err
}

// ProcessPalette is the offer list: the stored rows and every payload the
// process's live claims already name, as one sorted set. Only the stored half
// is writable, so it is one list assembled from the stored rows (an
// engineer's list, a station's new part) and the place a part is already in
// use. The claimed half is not backfilled into rows: a part the cell runs is
// not a name waiting for an engineer's decision.
func ProcessPalette(db DBTX, processID int64) ([]string, error) {
	rows, err := db.Query(`SELECT payload_code FROM process_payloads WHERE process_id = ?
		UNION
		SELECT payload_code FROM style_node_claims
		 WHERE payload_code <> ''
		   AND style_id IN (SELECT id FROM styles WHERE process_id = ? AND`+liveStyles+`)
		   AND`+liveClaims, processID, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, err
		}
		out = append(out, code)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}
