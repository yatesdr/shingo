package www

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"shingoedge/release"
)

// releaseRequest is the parsed body shared by the release endpoints that
// carry a disposition (apiReleaseOrder, apiReleaseNodeStagedOrders, and the
// changeover-wide release): what the station's release prompt and orders.js
// post. A body with no disposition takes buildReleaseDisposition's
// empty-Mode branch. The override-audit fields are optional and nil-safe:
//
//   - QtyByPartSuggested: per-part counts the chip grid was pre-populated
//     with at modal-open. Paired with QtyByPart for capture_lineside —
//     any (part, qty) where the operator-submitted value differs from the
//     suggested value writes a bin_uop_ledger override row at Core.
//   - PartialCount, PartialCountSuggested: operator-entered count and
//     baseline for a send_partial_back release. PartialCount supersedes the
//     server-side runtime read for the wire when set; PartialCountSuggested
//     pairs with it for the override audit.
//
// A client that sends none of them gets no override audit row at Core.
type releaseRequest struct {
	Disposition           string         `json:"disposition"`
	QtyByPart             map[string]int `json:"qty_by_part"`
	QtyByPartSuggested    map[string]int `json:"qty_by_part_suggested"`
	PartialCount          *int           `json:"partial_count"`
	PartialCountSuggested *int           `json:"partial_count_suggested"`
	CalledBy              string         `json:"called_by"`
	// NodeID optionally scopes a changeover release to ONE node's task.
	// Zero/absent = every task.
	NodeID int64 `json:"node_id,omitempty"`
	// Purpose names the decision a changeover release makes — the label of the
	// button pressed: "ready" (the line is ready for the next part) or
	// "tooling_done". Absent: the earliest decision each leg owes, which cannot
	// tell ready-again from tooling-done for an evac staged at its tooling wait.
	Purpose string `json:"purpose,omitempty"`
	// DeclareFull is a produce station's RELEASE FULL: the person says the
	// departing bin is full however short its count (ReleaseDisposition's).
	DeclareFull bool `json:"declare_full,omitempty"`
}

// parseReleaseRequest reads and validates the JSON body of a release endpoint
// that carries a disposition, returning the body or a 400-suitable error. An
// empty body is refused: a bare-body release reaches Core with no called_by
// and no remaining_uop, which skips the manifest sync silently. A missing or
// blank called_by in a JSON body is defaulted to "operator_station" with a
// log line, not refused. A purpose release does not know is refused, and so
// is a negative typed count (partial_count, a part's lineside pile).
// PIN: TestParseReleaseRequest_RejectsBareBody
// PIN: TestParseReleaseRequest_DefaultsEmptyCalledBy
func parseReleaseRequest(r *http.Request) (releaseRequest, error) {
	var req releaseRequest
	if r.ContentLength == 0 {
		return req, fmt.Errorf("release requires a JSON body with called_by")
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return req, err
	}
	// The board's purpose button names its decision and node in the URL (the
	// body is the release prompt's disposition); a body that names them wins.
	q := r.URL.Query()
	if req.Purpose == "" {
		req.Purpose = q.Get("purpose")
	}
	if req.NodeID == 0 && q.Get("node_id") != "" {
		id, err := strconv.ParseInt(q.Get("node_id"), 10, 64)
		if err != nil {
			return req, fmt.Errorf("invalid node_id %q", q.Get("node_id"))
		}
		req.NodeID = id
	}
	switch release.Purpose(req.Purpose) {
	case "", release.PurposeReady, release.PurposeToolingDone, release.PurposeSwap:
	default:
		return req, fmt.Errorf("unknown release purpose %q (want ready, tooling_done or swap)", req.Purpose)
	}
	if strings.TrimSpace(req.CalledBy) == "" {
		log.Printf("release: called_by empty, defaulting to operator_station (url=%s)", r.URL.Path)
		req.CalledBy = "operator_station"
	}
	// A negative typed count is refused: the bin count a person types on a
	// partial release, and each part's lineside pile. The floor keypad has no
	// sign; this is the door's own refusal.
	if req.PartialCount != nil && *req.PartialCount < 0 {
		return req, fmt.Errorf("partial_count must be 0 or more (got %d)", *req.PartialCount)
	}
	for part, qty := range req.QtyByPart {
		if qty < 0 {
			return req, fmt.Errorf("the lineside count for %s must be 0 or more (got %d)", part, qty)
		}
	}
	return req, nil
}
