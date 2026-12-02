// Package payloads holds the payload aggregate's persistence: payload
// templates, their manifests and carrier types (payload_bin_types), the parts
// table and the load-sequence registry. The root store keeps one-line delegate
// methods on *store.DB; reads that span payloads and bins or nodes stay there.
package payloads

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"shingocore/domain"
	"shingocore/store/internal/helpers"
)

// Payload is the payload template: domain.Payload under this package's name.
type Payload = domain.Payload

// SelectCols is the payloads column list ScanPayload reads, exported for the
// root store's cross-aggregate reads (store.DB.GetEffectivePayloads).
const SelectCols = `id, code, description, uop_capacity, robot_group, advanced_load_sequence, near_empty_enabled, near_empty_robot_group, near_empty_threshold_pct, tote_layers, uop_per_tote, created_at, updated_at`

// ScanPayload reads a single payloads row. Exported for cross-aggregate
// readers at the outer store/ level.
func ScanPayload(row interface{ Scan(...any) error }) (*Payload, error) {
	var p Payload
	err := row.Scan(&p.ID, &p.Code, &p.Description,
		&p.UOPCapacity, &p.RobotGroup, &p.AdvancedLoadSequence,
		&p.NearEmptyEnabled, &p.NearEmptyRobotGroup, &p.NearEmptyThresholdPct,
		&p.ToteLayers, &p.UOPPerTote, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// ScanPayloads reads all payloads rows from a *sql.Rows.
func ScanPayloads(rows *sql.Rows) ([]*Payload, error) {
	var payloads []*Payload
	for rows.Next() {
		p, err := ScanPayload(rows)
		if err != nil {
			return nil, err
		}
		payloads = append(payloads, p)
	}
	return payloads, rows.Err()
}

// lineCATID is one manifest line's cat id: its linked part's (a cat id belongs
// to the part, on the parts row), or, for a line with no part linked, which
// still carries its cat id in part_number, that part_number. A linked part
// with a blank cat id gives "", which PayloadCATIDs leaves out: its part
// number is not a cat id.
// PIN: TestPayloadCATIDs_ReadsAnUnrepointedLine
// PIN: TestPayloadCATIDs_LinkedPartWithNoCATIDContributesNothing
const lineCATID = `CASE WHEN pm.part_id IS NULL THEN pm.part_number ELSE COALESCE(pt.catid, '') END`

// PayloadCATIDs returns payload id to the distinct cat ids its manifest lines
// resolve to (lineCATID), comma-joined in order. A single-part payload yields
// one value; a kit yields its list, which the Edge splits into the style's
// part-identity set (the wrong-part guard accepts any member). A payload whose
// lines resolve to no cat id is left out, so the Edge derives nothing from it
// and the guard stands down.
// PIN: TestPayloadCATIDs
func PayloadCATIDs(db *sql.DB) (map[int64]string, error) {
	rows, err := db.Query(`SELECT pm.payload_id,
			string_agg(DISTINCT ` + lineCATID + `, ',' ORDER BY ` + lineCATID + `)
		FROM payload_manifest pm
		LEFT JOIN parts pt ON pt.id = pm.part_id
		WHERE ` + lineCATID + ` <> ''
		GROUP BY pm.payload_id`)
	if err != nil {
		return nil, fmt.Errorf("payload catids: %w", err)
	}
	defer rows.Close()
	out := make(map[int64]string)
	for rows.Next() {
		var payloadID int64
		var joined string
		if err := rows.Scan(&payloadID, &joined); err != nil {
			return nil, fmt.Errorf("scan payload catid: %w", err)
		}
		out[payloadID] = joined
	}
	return out, rows.Err()
}

// Create inserts a new payload template and sets p.ID on success.
func Create(db *sql.DB, p *Payload) error {
	return createRow(db, p)
}

// ErrCodeTaken marks a create refused by payloads.code's unique constraint:
// another payload holds the code, perhaps committed by a concurrent create
// after the caller looked. Matched by the constraint's name, so no other
// failure is mistaken for it.
var ErrCodeTaken = errors.New("payload code taken")

// codeKey is payloads.code's unique constraint, as Postgres names the
// baseline's inline UNIQUE.
const codeKey = "payloads_code_key"

// createRow is Create's INSERT, on a database or inside a transaction.
func createRow(db helpers.QueryRower, p *Payload) error {
	id, err := helpers.InsertID(db, `INSERT INTO payloads (code, description, uop_capacity, robot_group, advanced_load_sequence,
		near_empty_enabled, near_empty_robot_group, near_empty_threshold_pct, tote_layers, uop_per_tote)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING id`,
		p.Code, p.Description, p.UOPCapacity, p.RobotGroup, p.AdvancedLoadSequence,
		p.NearEmptyEnabled, p.NearEmptyRobotGroup, p.NearEmptyThresholdPct, p.ToteLayers, p.UOPPerTote)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == codeKey {
		return fmt.Errorf("create payload %q: %w: %w", p.Code, ErrCodeTaken, err)
	}
	if err != nil {
		return fmt.Errorf("create payload: %w", err)
	}
	p.ID = id
	return nil
}

// Update writes all payload columns by primary key, the tote numbers among
// them: every caller reads the row (Get) and lays its edit over it, so a door
// that does not edit a column writes back what it read.
// PIN: TestPayloadDoors_UpdateRoundTrip
func Update(db *sql.DB, p *Payload) error {
	return updateRow(db, p)
}

// execer is the write surface updateRow and the set writers need: a database
// or a transaction.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// updateRow is Update's UPDATE, on a database or inside a transaction.
func updateRow(db execer, p *Payload) error {
	_, err := db.Exec(`UPDATE payloads SET code=$1, description=$2, uop_capacity=$3, robot_group=$4,
		advanced_load_sequence=$5, near_empty_enabled=$6, near_empty_robot_group=$7,
		near_empty_threshold_pct=$8, tote_layers=$9, uop_per_tote=$10, updated_at=NOW() WHERE id=$11`,
		p.Code, p.Description, p.UOPCapacity, p.RobotGroup, p.AdvancedLoadSequence,
		p.NearEmptyEnabled, p.NearEmptyRobotGroup, p.NearEmptyThresholdPct, p.ToteLayers, p.UOPPerTote, p.ID)
	return err
}

// Sets is what a save states about a payload's two sets: its carrier types and
// its manifest. A nil field is a set the save did not state, and the stored
// one stands; a non-nil one, empty included, replaces it.
type Sets struct {
	BinTypeIDs *[]int64
	Manifest   *[]Line
}

// CreateWithSets inserts a payload and the sets the save states, in one
// transaction: a refusal from any part of it (a cat-id conflict in the
// manifest, which only the manifest write can see) leaves no payload behind.
// p.ID is set when the whole save commits, and left alone otherwise.
// PIN: TestPayloadSave_CreateCommitsTogetherOrNotAtAll
func CreateWithSets(db *sql.DB, p *Payload, sets Sets) error {
	return CreateWithSetsAlso(db, p, sets, func(*sql.Tx, int64) error { return nil })
}

// CreateWithSetsAlso is CreateWithSets with one more write about the new
// payload's id (also) in the same transaction: the row, its sets and that
// write commit together or not at all. The outer store composes it with
// another aggregate's write, which this package does not import
// (store.DB.CreatePayloadWithSetsAudited). A code another payload holds is
// ErrCodeTaken.
func CreateWithSetsAlso(db *sql.DB, p *Payload, sets Sets, also func(tx *sql.Tx, id int64) error) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	row := *p
	if err := createRow(tx, &row); err != nil {
		return err
	}
	if err := writeSetsTx(tx, row.ID, sets); err != nil {
		return err
	}
	if err := also(tx, row.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	p.ID = row.ID
	return nil
}

// UpdateWithSets writes a payload's row and the sets the save states, in one
// transaction: the row, its carrier types and its manifest change together or
// not at all.
// PIN: TestPayloadSave_UpdateCommitsTogetherOrNotAtAll
func UpdateWithSets(db *sql.DB, p *Payload, sets Sets) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if err := updateRow(tx, p); err != nil {
		return err
	}
	if err := writeSetsTx(tx, p.ID, sets); err != nil {
		return err
	}
	return tx.Commit()
}

// writeSetsTx replaces the sets the save states, carrier types first.
func writeSetsTx(tx *sql.Tx, payloadID int64, sets Sets) error {
	if sets.BinTypeIDs != nil {
		if err := setBinTypesTx(tx, payloadID, *sets.BinTypeIDs); err != nil {
			return err
		}
	}
	if sets.Manifest != nil {
		if err := replaceManifestTx(tx, payloadID, *sets.Manifest); err != nil {
			return err
		}
	}
	return nil
}

// Delete removes a payload template.
func Delete(db *sql.DB, id int64) error {
	_, err := db.Exec(`DELETE FROM payloads WHERE id=$1`, id)
	return err
}

// Get fetches a payload by ID.
func Get(db *sql.DB, id int64) (*Payload, error) {
	row := db.QueryRow(fmt.Sprintf(`SELECT %s FROM payloads WHERE id=$1`, SelectCols), id)
	return ScanPayload(row)
}

// GetByCode fetches a payload by its unique code.
func GetByCode(db *sql.DB, code string) (*Payload, error) {
	row := db.QueryRow(fmt.Sprintf(`SELECT %s FROM payloads WHERE code=$1`, SelectCols), code)
	return ScanPayload(row)
}

// List returns every payload ordered by code.
func List(db *sql.DB) ([]*Payload, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM payloads ORDER BY code`, SelectCols))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanPayloads(rows)
}

// SetBinTypes replaces a payload template's carrier types in one transaction.
// The INSERT is ON CONFLICT DO NOTHING: two concurrent calls for one payload
// can interleave their DELETE and INSERT, and one would otherwise trip over
// the other's committed rows (payload_bin_types_pkey) and fail a write whose
// end state is the one it asked for. The same transaction recomputes
// bins.undeclared_carrier_at for the bins carrying the payload
// (recomputeUndeclaredCarriersTx): that flag is a statement about this table,
// so a bin the edit lets pass loses it and one it no longer lets pass gains
// it, and the operator's list holds nothing already fixed.
func SetBinTypes(db *sql.DB, payloadID int64, binTypeIDs []int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if err := setBinTypesTx(tx, payloadID, binTypeIDs); err != nil {
		return err
	}
	return tx.Commit()
}

// setBinTypesTx is SetBinTypes inside the caller's transaction.
func setBinTypesTx(tx *sql.Tx, payloadID int64, binTypeIDs []int64) error {
	if _, err := tx.Exec(`DELETE FROM payload_bin_types WHERE payload_id=$1`, payloadID); err != nil {
		return err
	}
	for _, btID := range binTypeIDs {
		if _, err := tx.Exec(`INSERT INTO payload_bin_types (payload_id, bin_type_id) VALUES ($1, $2)
			ON CONFLICT (payload_id, bin_type_id) DO NOTHING`, payloadID, btID); err != nil {
			return err
		}
	}
	return recomputeUndeclaredCarriersTx(tx, payloadID)
}

// recomputeUndeclaredCarriersTx re-derives bins.undeclared_carrier_at for the
// bins carrying the payload whose rule just changed, after the DELETE and
// INSERT so it judges the new rule. COALESCE keeps an existing stamp, so the
// flag says how long a carrier has been wrong, not when its rule was last
// edited. A payload left with no rows constrains nothing (the sparse table,
// helpers.UndeclaredCarrierRuleSQL), so removing its last rule un-flags its
// bins.
func recomputeUndeclaredCarriersTx(tx *sql.Tx, payloadID int64) error {
	_, err := tx.Exec(`
		UPDATE bins b SET undeclared_carrier_at = CASE
		    WHEN `+helpers.UndeclaredCarrierRuleSQL("b.payload_code", "b.bin_type_id")+`
		    THEN COALESCE(b.undeclared_carrier_at, NOW())
		    ELSE NULL END
		WHERE b.payload_code <> ''
		  AND b.payload_code = (SELECT code FROM payloads WHERE id = $1)`, payloadID)
	if err != nil {
		return fmt.Errorf("recompute undeclared carriers for payload %d: %w", payloadID, err)
	}
	return nil
}
