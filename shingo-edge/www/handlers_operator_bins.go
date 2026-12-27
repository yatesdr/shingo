// handlers_operator_bins.go — operator-driven bin operations: load, request
// empty/full, clear (a bin, a loader's home, a node's order pointers), push a
// window's bin on its way, record a count, the loader's supply refusal and the
// line's answer, and the payload-manifest read from the Edge's catalog copy.

package www

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/orders"
)

// binSeen is the bin a press was made on, in its body: the bin its tile drew
// when the person opened the button, and which load of it; both 0 where the
// tile drew none. A bin on hold adds when the hold its row drew was put on.
type binSeen struct {
	BinID  *int64     `json:"bin_id"`
	Epoch  *int64     `json:"epoch"`
	HoldAt *time.Time `json:"hold_at"`
}

// loaderRequest is a REQUEST EMPTY's or a REQUEST FULL's body: the part, and each
// loader's tile as the screen drew it when the person opened the button, none on
// a screen with no loader. A body without the list is an old page's.
type loaderRequest struct {
	PayloadCode string             `json:"payload_code"`
	Seen        *[]domain.TileSeen `json:"seen"`
}

// loaderRequestOf reads a request's node and body; false has answered the page.
func loaderRequestOf(w http.ResponseWriter, r *http.Request) (id int64, part string, tiles []domain.TileSeen, ok bool) {
	var req loaderRequest
	id, err := parseID(r, "id")
	if err != nil {
		err = errors.New("invalid node id")
	} else if err = json.NewDecoder(r.Body).Decode(&req); err == nil && req.Seen == nil {
		err = errOldPage
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return 0, "", nil, false
	}
	return id, req.PayloadCode, *req.Seen, true
}

// errOldPage refuses a press that does not say what its screen drew: which bin and
// which load it is on, or what was coming to the loader it asks. It is from a page
// loaded before the station was upgraded to ask. A station's page reloads when it
// hears of a new build (sse.go, serverInstance), but a press can come first, a page
// whose first stream is to the new station has no older build to tell it from, and
// the Production page shows a banner and stays as it is.
var errOldPage = errors.New("this page is older than the station: refresh the page, then press again")

// drawn is the bin as the engine takes it, or errOldPage. Nothing is filled in
// for a page that did not say.
// PIN: TestBinPress_FromAPageBeforeTheUpgrade
func (b binSeen) drawn() (orders.SeenBin, error) {
	if b.BinID == nil || b.Epoch == nil {
		return orders.SeenBin{}, errOldPage
	}
	return orders.SeenBin{ID: *b.BinID, Epoch: *b.Epoch, HoldAt: b.HoldAt}, nil
}

func (h *Handlers) apiLoadBin(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	var req struct {
		binSeen
		PayloadCode string                        `json:"payload_code"`
		UOPCount    *int64                        `json:"uop_count"`
		Manifest    []protocol.IngestManifestItem `json:"manifest"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	seen, err := req.drawn()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeTap(w, r, h.orchestration.LoadBin(id, seen, req.PayloadCode, req.UOPCount, req.Manifest))
}

// writeTap answers a LOAD, a CLEAR, a PUSH or a count: still out with Core
// (writeAskPending), refused (writeRefusal), or done. A tap Core did while the
// bin has no trip out (engine.TripError) is done, and its answer carries the
// sentence, which the station shows beside the tap's own (operator-util.js
// postAction): warn where a person has something to do about it.
// PIN: TestWriteTap
func writeTap(w http.ResponseWriter, r *http.Request, err error) {
	if err != nil && writeAskPending(w, r, err) {
		return
	}
	body := map[string]any{"status": "ok"}
	var noTrip *engine.TripError
	switch {
	case errors.As(err, &noTrip):
		body["message"], body["warn"] = noTrip.Error(), noTrip.Warn
	case err != nil:
		writeRefusal(w, http.StatusBadRequest, err)
		return
	}
	writeJSONWithTrigger(w, r, body, "refreshMaterial")
}

func (h *Handlers) apiRequestEmptyBin(w http.ResponseWriter, r *http.Request) {
	id, part, tiles, ok := loaderRequestOf(w, r)
	if !ok {
		return
	}
	_, err := h.orchestration.RequestEmptyBin(id, part, tiles)
	if err != nil {
		// At a loader the empty is Core's to order (loader.retrieve): an answer
		// still coming is "sent", not a refusal.
		// A second press while the first waits for Core is a notice, as from the
		// other request buttons (writeMaterialRequestError).
		if !writeAskPending(w, r, err) {
			writeRefusal(w, http.StatusBadRequest, err)
		}
		return
	}
	writeActionOK(w, r, "refreshMaterial")
}

func (h *Handlers) apiRequestFullBin(w http.ResponseWriter, r *http.Request) {
	id, part, tiles, ok := loaderRequestOf(w, r)
	if !ok {
		return
	}
	_, err := h.orchestration.RequestFullBin(id, part, tiles)
	if err != nil {
		// The full is Core's to order (loader.retrieve), as the empty is: an
		// answer still coming is "sent", and a second press meanwhile a notice.
		if !writeAskPending(w, r, err) {
			writeRefusal(w, http.StatusBadRequest, err)
		}
		return
	}
	writeActionOK(w, r, "refreshMaterial")
}

// apiClearLoaderHome clears a dedicated loader's home: the driver has pulled
// the full, then tapped. It is one request to Core (Engine.ClearLoaderHome),
// which makes the checks, records the zero and authors whatever moves the
// partial home. Recorded, the answer is 200 with the board's one sentence for
// what Core did (engine.HomeClearTrade when two robots trade the bins), the
// board's success toast. Core's 409 (engine.HomeClearRefused) is shown in place
// of the confirm's buttons; a node Core cannot clear is 400; any other failure
// reaching Core is 502. One pressed while an earlier press there waits for Core,
// or before Core is heard, is a notice (writeRefusal). The body carries the bin
// the home's tile drew.
func (h *Handlers) apiClearLoaderHome(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	var body binSeen
	_ = json.NewDecoder(r.Body).Decode(&body) // no body at all is an old page's
	seen, err := body.drawn()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sentence, err := h.orchestration.ClearLoaderHome(id, seen)
	if err != nil {
		if writeAskPending(w, r, err) {
			return
		}
		var refused *engine.HomeClearRefused
		if errors.As(err, &refused) {
			writeError(w, http.StatusConflict, refused.Sentence)
			return
		}
		var invalid *engine.HomeClearInvalid
		if errors.As(err, &invalid) {
			writeError(w, http.StatusBadRequest, invalid.Sentence)
			return
		}
		writeRefusal(w, http.StatusBadGateway, err)
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok", "message": sentence}, "refreshMaterial")
}

func (h *Handlers) apiClearBin(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	// layers is optional: the height the operator declared on the CLEAR panel
	// ("<type> · N high"); absent, no height is declared.
	var body struct {
		binSeen
		BinTypeCode string `json:"bin_type_code"`
		// Unload is the second tap on a partial Core holds in its home.
		Unload bool `json:"unload"`
		Layers *int `json:"layers"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body) // no body at all is an old page's
	seen, err := body.drawn()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeTap(w, r, h.orchestration.ClearBin(id, seen, body.BinTypeCode, body.Unload, body.Layers))
}

// apiRecordCount is the operator declaring the count on the carrier in front of
// them. The number goes to Core, which records it and broadcasts the
// correction; the local cache is written from Core's reply so the two sides
// hold the same number. A refusal from Core surfaces here rather than being
// swallowed — an operator who corrected a count has to know it landed.
//
// The station card's COUNT on a held partial calls it: a person declaring what
// a carrier waiting in its partial home holds, which Core records and from
// which the carrier is held.
func (h *Handlers) apiRecordCount(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	var body struct {
		binSeen
		ActualUOP int    `json:"actual_uop"`
		Actor     string `json:"actor"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	seen, err := body.drawn()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	actor := body.Actor
	if actor == "" {
		actor = "operator"
	}
	writeTap(w, r, h.orchestration.RecordBinCount(id, seen, body.ActualUOP, actor))
}

// apiPayloadManifest answers the Production and Orders pages' manifest reads,
// and the load modal's for a part its station view carries no load template
// for, from the Edge's copy of Core's catalog feed, with no call to Core: the
// row's template lines (CatalogEntry.TemplateLines: a row with no lines
// answers as a one-line template of itself) and UOP capacity. Only a payload
// the copy has no row for answers no lines, the one case the screens call "No
// manifest template". How current the copy is, the feed's own "as of" says.
// PIN: TestAPIPayloadManifest_ServesTheCatalogCopy
func (h *Handlers) apiPayloadManifest(w http.ResponseWriter, r *http.Request) {
	code := chi.URLParam(r, "code")
	if code == "" {
		writeJSON(w, map[string]any{"uop_capacity": 0, "items": []struct{}{}})
		return
	}
	entry, err := h.engine.CatalogService().GetByCode(code)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, map[string]any{"uop_capacity": 0, "items": []struct{}{}})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "read catalog: "+err.Error())
		return
	}
	writeJSON(w, map[string]any{"uop_capacity": entry.UOPCapacity, "items": entry.TemplateLines()})
}

// apiClearNodeOrders drops both runtime order pointers on a node: the one
// button on its page that destroys state without asking, so it logs what it
// discarded. No request logger runs under www/, and without the line a node
// that lost a live staged leg this way reads like one that never had one. The
// read comes before the write, and its failure is not fatal: being unable to
// say what is destroyed is a reason to say so, not to refuse the clear.
func (h *Handlers) apiClearNodeOrders(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	nodeName := ""
	if node, nerr := h.engine.ProcessService().GetNode(id); nerr == nil && node != nil {
		nodeName = node.CoreNodeName
	}
	if rt, rerr := h.engine.ProcessService().EnsureNodeRuntime(id); rerr == nil && rt != nil {
		log.Printf("clear node orders: node %d (%s) active_order_id=%s staged_order_id=%s — both discarded by operator",
			id, nodeName, orderRef(rt.ActiveOrderID), orderRef(rt.StagedOrderID))
	} else {
		log.Printf("clear node orders: node %d (%s) — both pointers discarded by operator; could not read them first: %v",
			id, nodeName, rerr)
	}
	if err := h.engine.ProcessService().ClearNodeRuntimeOrders(id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshMaterial")
}

// orderRef renders a nullable order pointer for a log line. "none" rather than
// "0" or "<nil>", because the whole value of the line is telling apart a slot
// that held nothing from a slot that held something.
func orderRef(id *int64) string {
	if id == nil {
		return "none"
	}
	return strconv.FormatInt(*id, 10)
}

// apiRefuseSupply records the loader operator's "I cannot fill this call" for
// one card, and apiUndoSupplyRefusal takes it back.
//
// Both take (process node, payload) — the card — never a bare payload, so the
// control cannot be aimed at something nobody asked for: the endpoint has no
// way to name it.
func (h *Handlers) apiRefuseSupply(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	var req struct {
		PayloadCode string `json:"payload_code"`
		RefusedBy   string `json:"refused_by"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.orchestration.RefuseSupply(id, req.PayloadCode, req.RefusedBy); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshMaterial")
}

func (h *Handlers) apiUndoSupplyRefusal(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	var req struct {
		PayloadCode string `json:"payload_code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.orchestration.UndoSupplyRefusal(id, req.PayloadCode); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshMaterial")
}

// apiAckSupplyRefusal records the cell operator's answer — WAIT or CHANGE OVER.
//
// Both are real answers to a real question and one of them must be given; there
// is no dismiss. CHANGE OVER records here and the HMI then opens the existing
// changeover picker, because the operator still has to say which style — the ack
// is the decision, the picker is the destination.
func (h *Handlers) apiAckSupplyRefusal(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	var req struct {
		LoaderNode  string `json:"loader_node"`
		PayloadCode string `json:"payload_code"`
		Choice      string `json:"choice"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.orchestration.AckSupplyRefusal(id, req.LoaderNode, req.PayloadCode, req.Choice); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshMaterial")
}

// apiPushBin sends a window's bin on its way: PUSH and PUSH EMPTY (bin.push).
// The node in the path is the window, and the body carries the bin its tile
// showed.
// PIN: TestOperatorStations_APendingPushBinIsHeldAsAnAsk
func (h *Handlers) apiPushBin(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil || id == 0 {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	var req binSeen
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	seen, err := req.drawn()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeTap(w, r, h.orchestration.PushBin(id, seen))
}
