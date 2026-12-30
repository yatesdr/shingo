// Pre-flight inventory check: the flow composer's draft asks it, through the
// preflight read-ask, whether each part has a bin free and whether it has one
// at all. A changeover start does not ask; it reads the sourcing feed.

package service

import (
	"context"
	"errors"
	"fmt"

	"shingocore/store/bins"
)

// PreflightResult is the result of a multi-payload preflight call, each list
// in request order. Missing is "no bin free right now": the bins may all be
// reserved, claimed, locked or staged for somebody else, the changeover
// preflight's advisory question, congestion that comes free. Absent is "no
// bin of the payload at all", free, reserved or claimed, wherever it stands,
// a robot included: the one answer the Edge's dry-source guard may refuse a
// request on, since there is nothing to wait for. A payload in Absent is
// always in Missing.
type PreflightResult struct {
	Missing []string `json:"missing"`
	Absent  []string `json:"absent"`
}

// ErrPreflightEmptyCode refuses a preflight that names a blank part.
var ErrPreflightEmptyCode = errors.New("preflight: empty payload code in request")

// PreflightAvailability reads, plant-wide, which payloads dispatch could source
// a bin of right now. It composes bins.BinSourceableSQL — the one sourcing
// predicate — so what this promises an operator at changeover is what
// FindSourceFIFO will actually pick, minus the FIFO ordering and limit. Two
// statements: the sourceable payloads and the present ones (presentPayloads).
func (s *InventoryService) PreflightAvailability(ctx context.Context, payloads []string) (PreflightResult, error) {
	result := PreflightResult{
		Missing: []string{},
		Absent:  []string{},
	}
	if len(payloads) == 0 {
		return result, nil
	}

	for _, p := range payloads {
		if p == "" {
			return result, ErrPreflightEmptyCode
		}
	}

	// Build a parameterized IN (...) clause. Postgres needs explicit
	// placeholders; ANY($1::text[]) would also work but per-driver
	// support varies — stick with the explicit placeholder pattern.
	placeholders := make([]byte, 0, len(payloads)*4)
	args := make([]any, 0, len(payloads))
	for i, p := range payloads {
		if i > 0 {
			placeholders = append(placeholders, ',')
		}
		placeholders = append(placeholders, '$')
		placeholders = append(placeholders, []byte(fmt.Sprintf("%d", i+1))...)
		args = append(args, p)
	}

	sourceable, err := s.payloadsWhere(ctx, string(placeholders), args, bins.BinSourceableSQL("b.payload_code"))
	if err != nil {
		return result, fmt.Errorf("preflight: %w", err)
	}
	present, err := s.presentPayloads(ctx, string(placeholders), args)
	if err != nil {
		return result, err
	}

	// Missing and Absent in request order, so the operator UI sees a stable list.
	for _, p := range payloads {
		if !sourceable[p] {
			result.Missing = append(result.Missing, p)
		}
		if !present[p] {
			result.Absent = append(result.Absent, p)
		}
	}
	return result, nil
}

// payloadsWhere is the set of the requested payloads with at least one bin
// matching cond, one statement.
func (s *InventoryService) payloadsWhere(ctx context.Context, placeholders string, args []any, cond string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT b.payload_code
		FROM bins b
		JOIN nodes n ON n.id = b.node_id
		WHERE b.payload_code IN (`+placeholders+`)
		  AND `+cond, args...)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		out[code] = true
	}
	return out, rows.Err()
}

// presentPayloads is the set of the requested payloads with a bin that exists
// as stock at all (free, reserved, claimed, locked or staged, wherever it
// stands, a robot's carrier node included); only bins out of service and bins
// on disabled nodes are left out, and a payload not in it is Absent. It is not
// a sourcing reader and should not become one: stock that exists is stock a
// request can wait for. It shares only the status rule
// (bins.SourceableStatusSQL).
func (s *InventoryService) presentPayloads(ctx context.Context, placeholders string, args []any) (map[string]bool, error) {
	present, err := s.payloadsWhere(ctx, placeholders, args, bins.BinPresentSQL)
	if err != nil {
		return nil, fmt.Errorf("preflight: presence %w", err)
	}
	return present, nil
}
