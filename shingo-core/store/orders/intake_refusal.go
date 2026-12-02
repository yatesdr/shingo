package orders

import (
	"database/sql"
	"errors"
	"time"

	"shingo/protocol/clock"
)

// IntakeRefusal is Core's record that it refused one leg of a pair at intake.
// A refused request leaves no order row, so a partner whose sibling pointer
// names it could not tell "refused" (a failure with a reason) from "not
// received yet" (a wait the sibling's intake ends); read as the second, the
// surviving leg would wait for ever.
//
// dispatch's refuseComplexIntake writes one for a refused request that names a
// sibling and has no row of its own; the pair rule (coordinatedPairLegs) reads
// it when the partner's row is absent, so a retry accepted later under the same
// uuid outranks it.
type IntakeRefusal struct {
	EdgeUUID  string
	ErrorCode string
	Detail    string
	RefusedAt time.Time
}

// RecordIntakeRefusal stores a refusal. A repeat refusal of the same uuid
// replaces the earlier one, so the partner's failure quotes the latest reason.
func RecordIntakeRefusal(db *sql.DB, edgeUUID, code, detail string) error {
	_, err := db.Exec(`
		INSERT INTO order_intake_refusals (edge_uuid, error_code, detail, refused_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (edge_uuid) DO UPDATE SET
			error_code = EXCLUDED.error_code,
			detail     = EXCLUDED.detail,
			refused_at = EXCLUDED.refused_at`,
		edgeUUID, code, detail, clock.Now().UTC())
	return err
}

// GetIntakeRefusal returns the refusal on record for edgeUUID, or nil when Core
// has not refused it.
func GetIntakeRefusal(db *sql.DB, edgeUUID string) (*IntakeRefusal, error) {
	r := &IntakeRefusal{}
	err := db.QueryRow(`
		SELECT edge_uuid, error_code, detail, refused_at
		FROM order_intake_refusals WHERE edge_uuid = $1`, edgeUUID).
		Scan(&r.EdgeUUID, &r.ErrorCode, &r.Detail, &r.RefusedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}
