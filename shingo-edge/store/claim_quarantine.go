package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"shingo/protocol"
	"shingoedge/store/schema"
)

// ClaimQuarantineTable is where QuarantineLoaderClaims moves a stored
// manual_swap claim. Core owns a loader's configuration and serves it through
// domain.Loader.SynthClaim, so a stored manual_swap row is a second authority
// that disagrees once the loader changes at Core. The rows are moved, not
// deleted, because an operator wrote them; no claim reader reads this table, so
// a row stops counting when it lands, and comes back with:
//
//	INSERT INTO style_node_claims (<the claim columns>)
//	SELECT <the claim columns> FROM style_node_claims_quarantine WHERE id = ?;
//
// That is why the table mirrors style_node_claims column for column.
// PIN: TestClaimQuarantine_MirrorsEveryClaimColumn
const ClaimQuarantineTable = "style_node_claims_quarantine"

// ClaimQuarantineReason is stamped on every moved row and repeated in every log
// line. One predicate, one reason: there is no per-row judgement to record.
const ClaimQuarantineReason = "Core owns loader configuration; a stored manual_swap claim is a second authority"

// QuarantinedClaim identifies one moved row: enough to name it in a log line a
// person reads on the floor, and enough to find it again in the archive.
type QuarantinedClaim struct {
	ID           int64
	StyleID      int64
	CoreNodeName string
	PayloadCode  string
}

// CountLoaderClaims reports how many stored manual_swap claims exist. The
// Engine's reconcileLoaderClaims asks it on an empty loader set, to log its
// refusal when the refusal withheld something and stay quiet otherwise.
func (db *DB) CountLoaderClaims() (int, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM style_node_claims WHERE swap_mode = ?`,
		string(protocol.SwapModeManualSwap)).Scan(&n)
	return n, err
}

// QuarantineLoaderClaims moves every stored manual_swap claim into
// ClaimQuarantineTable in one transaction and returns what it moved; with
// nothing to move it writes nothing. The predicate is every stored manual_swap
// row, not only those outside syncLoaderKeys: Core owns loaders, so none should
// be stored. The keys are recorded on each moved row. An empty set is refused
// as a failed projection: Core should send no node list when its loader build
// fails (TestNodeListResponse_LoaderBuildFailure_SendsNothing), and the refusal
// keeps the rows if an empty set arrives anyway. Foreign keys are off on the
// Edge (store.Open), so this clears the three claim-id columns whose declared
// ON DELETE SET NULL would not run.
// PIN: TestFirstLoaderSync_MovesTheStoredClaim
func (db *DB) QuarantineLoaderClaims(syncLoaderKeys []string) ([]QuarantinedClaim, error) {
	if len(syncLoaderKeys) == 0 {
		return nil, fmt.Errorf("quarantine refused: the incoming loader set is empty, which is a failed projection rather than a plant with no loaders")
	}
	// The root store, not store/processes, holds this because it reads the claim
	// columns through store/schema, which depguard's store-sub-pkg-isolation
	// denies a store sub-package (.golangci.yml).
	cols, err := schema.Columns(db.DB, "style_node_claims")
	if err != nil {
		return nil, fmt.Errorf("quarantine: read claim columns: %w", err)
	}
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.Name
	}
	keysJSON, err := json.Marshal(syncLoaderKeys)
	if err != nil {
		return nil, fmt.Errorf("quarantine: encode loader keys: %w", err)
	}

	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after a successful Commit

	mode := string(protocol.SwapModeManualSwap)

	// The report is read inside the transaction so it names exactly the rows the
	// DELETE below removes, rather than a set that may have changed since.
	rows, err := tx.Query(`SELECT id, style_id, core_node_name, payload_code
		FROM style_node_claims WHERE swap_mode = ? ORDER BY id`, mode)
	if err != nil {
		return nil, err
	}
	var moved []QuarantinedClaim
	for rows.Next() {
		var q QuarantinedClaim
		if err := rows.Scan(&q.ID, &q.StyleID, &q.CoreNodeName, &q.PayloadCode); err != nil {
			rows.Close()
			return nil, err
		}
		moved = append(moved, q)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(moved) == 0 {
		return nil, nil
	}

	list := strings.Join(names, ", ")
	if _, err := tx.Exec(`INSERT INTO `+ClaimQuarantineTable+` (`+list+`,
			quarantined_at, quarantined_reason, quarantined_sync_loader_count, quarantined_sync_loader_keys)
		SELECT `+list+`, ?, ?, ?, ? FROM style_node_claims WHERE swap_mode = ?`,
		time.Now().UTC().Format(time.RFC3339), ClaimQuarantineReason, len(syncLoaderKeys), string(keysJSON), mode); err != nil {
		return nil, fmt.Errorf("quarantine: archive rows: %w", err)
	}

	const doomed = `SELECT id FROM style_node_claims WHERE swap_mode = ?`
	for _, stmt := range []string{
		`UPDATE process_node_runtime_states SET active_claim_id = NULL WHERE active_claim_id IN (` + doomed + `)`,
		`UPDATE changeover_node_tasks SET from_claim_id = NULL WHERE from_claim_id IN (` + doomed + `)`,
		`UPDATE changeover_node_tasks SET to_claim_id = NULL WHERE to_claim_id IN (` + doomed + `)`,
	} {
		if _, err := tx.Exec(stmt, mode); err != nil {
			return nil, fmt.Errorf("quarantine: clear claim references: %w", err)
		}
	}

	if _, err := tx.Exec(`DELETE FROM style_node_claims WHERE swap_mode = ?`, mode); err != nil {
		return nil, fmt.Errorf("quarantine: remove archived rows: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return moved, nil
}
