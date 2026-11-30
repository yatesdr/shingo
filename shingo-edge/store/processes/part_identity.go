// part_identity.go — a process's live styles with the part identities their
// produce claims carry, in one query. The engine derives a style's
// part-identity set (the CATIDs the press may stamp while running it) from its
// produce claims' catalog rows, for every style of the process on a PLC part
// change (engine processStyleCATIDSets), so the process-wide read is one
// statement, not a claim list and a catalog lookup per claim per style. The
// derivation rules (the manual pin wins, a catalog value splits on commas)
// stay in the engine, so the catalog values come back raw.

package processes

import (
	"database/sql"
	"fmt"

	"shingo/protocol"
)

// StylePartIdentity is one live style of a process and the raw catalog CATID
// value of each of its produce claims' payloads.
type StylePartIdentity struct {
	StyleID int64
	Name    string
	// ExpectedCATID is the style's manual pin, verbatim ("" when none). The
	// engine treats a non-blank pin as the whole set.
	ExpectedCATID string
	// CatalogCATIDs holds one entry per produce claim whose payload has a
	// catalog row with a non-blank CATID — the catalog's own comma-joined
	// convention, unsplit. A produce claim whose payload is absent from the
	// catalog, or whose catalog CATID is blank, contributes no entry, exactly
	// as the per-style derivation skipped it.
	CatalogCATIDs []string
	// ProduceClaims counts the style's live produce claims with a payload,
	// catalog row or not: zero is a consume-only style, whose set the catalog
	// can never supply.
	ProduceClaims int
	// Active and Target say the style is the process's active style, or its
	// open changeover's target, read in the same statement.
	Active bool
	Target bool
}

// ListStylePartIdentitiesByProcess returns every live style of the process,
// in name order, with its produce claims' catalog CATIDs, in one query; a
// retired style is no candidate the press can be running. Both joins are LEFT,
// so a style with no produce claim, or none in the catalog, still comes back
// with no CATIDs: engine stylesForCATID's zero/one/many answer needs every live
// style. The retired-claim filter sits in the claim join's ON for the same
// reason (in the WHERE it would drop the style), so a retired claim adds no
// CATID.
func ListStylePartIdentitiesByProcess(db *sql.DB, processID int64) ([]StylePartIdentity, error) {
	rows, err := db.Query(`SELECT s.id, s.name, COALESCE(s.expected_catid, ''), COALESCE(pc.catid, ''), c.id IS NOT NULL,
			COALESCE(p.active_style_id = s.id, 0), COALESCE(p.target_style_id = s.id, 0)
		FROM styles s
		JOIN processes p ON p.id = s.process_id
		LEFT JOIN style_node_claims c ON c.style_id = s.id AND c.role = ? AND c.payload_code != '' AND c.retired_at IS NULL
		LEFT JOIN payload_catalog pc ON pc.code = c.payload_code
		WHERE s.process_id = ? AND s.deleted_at IS NULL
		ORDER BY s.name, s.id, c.id`, string(protocol.ClaimRoleProduce), processID)
	if err != nil {
		return nil, fmt.Errorf("style part identities for process %d: %w", processID, err)
	}
	defer rows.Close()

	var out []StylePartIdentity
	for rows.Next() {
		var (
			id       int64
			name     string
			expected string
			catid    string
			produce  bool
			active   bool
			target   bool
		)
		if err := rows.Scan(&id, &name, &expected, &catid, &produce, &active, &target); err != nil {
			return nil, fmt.Errorf("style part identities for process %d: scan: %w", processID, err)
		}
		// Rows arrive grouped by style (ORDER BY s.name, s.id); the first row
		// of a style opens its entry, every row's catalog value joins it.
		if len(out) == 0 || out[len(out)-1].StyleID != id {
			out = append(out, StylePartIdentity{StyleID: id, Name: name, ExpectedCATID: expected, Active: active, Target: target})
		}
		if produce {
			out[len(out)-1].ProduceClaims++
		}
		if catid != "" {
			last := &out[len(out)-1]
			last.CatalogCATIDs = append(last.CatalogCATIDs, catid)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("style part identities for process %d: %w", processID, err)
	}
	return out, nil
}
