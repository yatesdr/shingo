package www

// door_http_test.go — the machine doors' HTTP adapters, kept for the doors'
// body pins only.
//
// Core answers an Edge's acts as asks only (protocol.AskKinds, Doors.AskDoors);
// the routes that served the same bodies over unauthenticated HTTP are gone
// (TestCensus_AskKinds fences them out of router.go). These are those
// adapters as they were, served to an httptest recorder, so the pins written
// against a body's status, sentence and bytes read as before. The ask adapters
// answer through the same bodies (door_ask_agreement_test.go).

import (
	"encoding/json"
	"net/http"

	"shingo/protocol"
	"shingocore/asks"
)

// serveDoor is a door's HTTP adapter: decode the request (a body that does not
// decode is a 400 with bad's sentence), call the body, write its Result.
func serveDoor[T any](w http.ResponseWriter, r *http.Request, bad func(error) string, body func(T) asks.Result) {
	var req T
	if err := decodeDoor(r.Body, &req); err != nil {
		writeResult(w, badRequest(bad(err)))
		return
	}
	writeResult(w, body(req))
}

// writeResult writes a door's Result as the doors always have: JSON, the
// status (an accept's implicit), and the body — a refusal with no body of its
// own is written as doorRefusal, the sentence and its rows, which with no
// rows is the bytes jsonError writes.
func writeResult(w http.ResponseWriter, res asks.Result) {
	body := res.Body
	if body == nil && res.Status != http.StatusOK {
		body = doorRefusal{Error: res.Sentence, Rows: res.Rows}
	}
	w.Header().Set("Content-Type", "application/json")
	if res.Status != http.StatusOK {
		w.WriteHeader(res.Status)
	}
	_ = json.NewEncoder(w).Encode(body)
}

// apiTelemetryHeldPartials lists the held partials of one part, oldest held
// first: a finish-later claim's REQUEST shows them for the operator to pick.
// GET /api/telemetry/held-partials?payload=CODE — the adapter over
// Doors.heldPartials, which the held_partials ask answers through too.
func (h *Handlers) apiTelemetryHeldPartials(w http.ResponseWriter, r *http.Request) {
	writeResult(w, h.doors().heldPartials(r.URL.Query().Get("payload")))
}

// apiBinLoad sets the manifest on the bin at a node. Direct HTTP replacement
// for bin loading — synchronous, returns updated bin state.
// POST /api/telemetry/bin-load — the adapter over Doors.binLoad, which the
// bin.load ask answers through too.
func (h *Handlers) apiBinLoad(w http.ResponseWriter, r *http.Request) {
	serveDoor(w, r, errText, func(req protocol.BinLoadRequest) asks.Result {
		return h.doors().binLoad(press{}, req, false)
	})
}

// apiBinCount records a count an operator made at the line, against the bin at
// a node: POST /api/telemetry/bin-count, the adapter over Doors.binCount (the
// bin.count ask answers through it too). It is the bins page's cycle count, said
// at the line: the same service, audit rows, go-count-this flag clear and
// UOPAdjustments to the stations the landing's rule addresses, inside the
// count's transaction; not an epoch bump (store/bins.RecordCount). The ask's
// reply carries the asking station's fence (as_of_net, as_of_seq,
// as_of_station) so it rebases where the announcement will; this adapter names
// no station, so its reply carries none.
// PIN: TestLineCount_BroadcastsFencedAndRepliesWithTheFence
func (h *Handlers) apiBinCount(w http.ResponseWriter, r *http.Request) {
	serveDoor(w, r, errText, func(req protocol.BinCountRequest) asks.Result {
		return h.doors().binCount(press{}, req)
	})
}

// apiBinClear clears the manifest on the bin at a node: POST
// /api/telemetry/bin-clear, the adapter over Doors.binClear (the bin.clear ask
// answers through it too). An optional bin_type_code re-types the carrier in
// the clear's transaction (an unknown code is 400; it is not checked against
// the node's types); absent leaves bin_type_id alone. An optional layers is the
// declared height: the tote count is written as layers × the type's totes per
// layer, with a ledger row; a negative height is 400 before any write. Two carts
// ignore the code and are stamped in the transaction (bins.ResolveBareStampTx):
//   - at a stage 1 window, the cart takes its type's bare marker; a stage 1
//     with nowhere to send the cart is refused 409 before the clear.
//   - a bare cart anywhere else takes its carrier back, even from an older
//     Edge that still posts PUSH AS <type>.
//
// cleared_bin_type_code is the cart's type as an operator knows it, never a marker.
func (h *Handlers) apiBinClear(w http.ResponseWriter, r *http.Request) {
	serveDoor(w, r, errText, func(req protocol.BinClearRequest) asks.Result {
		return h.doors().binClear(press{}, req, false)
	})
}

// apiClearHome clears a dedicated loader's home: Core declares its carrier
// empty and brings a buffer partial of the home's part to it, choosing how
// (engine.ClearLoaderHome). POST /api/telemetry/clear-home, the adapter over
// Doors.clearHome for the station the body names (the clear_home ask answers
// through it for its envelope's station). 200 carries the arm, the clear's
// parent uuid and the carrier's id and new delta epoch (arm "none", with the
// sentence in detail, when the zero is recorded and no job could take the
// carrier). 409 is a second clear of a home whose clear is live, a held partial
// there, or a bin that is no longer the one the person saw; a request naming no
// clearable home is 400.
func (h *Handlers) apiClearHome(w http.ResponseWriter, r *http.Request) {
	type stationed struct {
		protocol.ClearHomeRequest
		Station string `json:"station"`
	}
	serveDoor(w, r, errText, func(req stationed) asks.Result {
		return h.doors().clearHome(press{station: req.Station}, req.ClearHomeRequest)
	})
}

// apiBinQualityHold is the machine path (telemetry group) the Edge's station
// action calls: set or clear one bin's hold marker. Keyed by bin_id — the
// Edge reads the bin off the node and carries Core's authoritative id, the
// same id its containment move order binds. The adapter over
// Doors.binQualityHold, which the bin.quality_hold ask answers through too.
func (h *Handlers) apiBinQualityHold(w http.ResponseWriter, r *http.Request) {
	var req protocol.QualityHoldRequest
	if err := decodeDoor(r.Body, &req); err != nil {
		writeResult(w, badRequest(errText(err)))
		return
	}
	res := h.doors().binQualityHold(press{}, req)
	if res.Status == http.StatusOK {
		// The accept is a bare encode with no Content-Type of its own, as it
		// always was (TestBinQualityHoldDoor_AcceptHasNoContentType).
		_ = json.NewEncoder(w).Encode(res.Body)
		return
	}
	writeResult(w, res)
}

// apiReleasePoints answers what releasing each named order would let its
// robot do next: the nodes its pending segment enters and the lifts it waits
// on (dispatch.ReleasePoints).
// POST /api/release/points — the adapter over Doors.releasePoints, for the
// station_id the body names; the release_points ask answers through the same
// body for its envelope's station, and its request carries none.
func (h *Handlers) apiReleasePoints(w http.ResponseWriter, r *http.Request) {
	type stationed struct {
		protocol.ReleasePointsRequest
		StationID string `json:"station_id"`
	}
	serveDoor(w, r, releasePointsDecodeErr, func(req stationed) asks.Result {
		return h.doors().releasePoints(req.StationID, req.ReleasePointsRequest)
	})
}

// apiInventoryPreflight wraps InventoryService.PreflightAvailability for the
// HTTP boundary: the adapter over Doors.preflight, which the preflight ask
// answers through too.
//
// Request:  protocol.PreflightRequest
// Response: protocol.PreflightResponse (missing, absent)
func (h *Handlers) apiInventoryPreflight(w http.ResponseWriter, r *http.Request) {
	serveDoor(w, r, preflightDecodeErr, func(req protocol.PreflightRequest) asks.Result {
		return h.doors().preflight(r.Context(), req)
	})
}
