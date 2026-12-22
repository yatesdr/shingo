// handlers_operator_bins.go — operator-driven bin operations: load, request
// empty/full, clear (a bin, a loader's home, a node's order pointers), the
// market's bins and pull, push an empty out, record a count, the loader's
// supply refusal and the cell's answer, and the payload-manifest read from the
// Edge's catalog copy.

package www

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/engine"
)

func (h *Handlers) apiLoadBin(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	var req struct {
		PayloadCode string                        `json:"payload_code"`
		UOPCount    *int64                        `json:"uop_count"`
		Manifest    []protocol.IngestManifestItem `json:"manifest"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.orchestration.LoadBin(id, req.PayloadCode, req.UOPCount, req.Manifest); err != nil {
		if writeAskPending(w, r, err) {
			return
		}
		writeRefusal(w, http.StatusBadRequest, err)
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshMaterial")
}

func (h *Handlers) apiRequestEmptyBin(w http.ResponseWriter, r *http.Request) {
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
	_, err = h.orchestration.RequestEmptyBin(id, req.PayloadCode)
	if err != nil {
		// At a loader the empty is Core's to order (loader.retrieve): an answer
		// still coming is "sent", not a refusal.
		if writeAskPending(w, r, err) {
			return
		}
		// A second press while the first waits for Core is a notice, as from the
		// other request buttons (writeMaterialRequestError).
		if advisory(err) {
			writeAdvisoryRefusal(w, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeActionOK(w, r, "refreshMaterial")
}

func (h *Handlers) apiRequestFullBin(w http.ResponseWriter, r *http.Request) {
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
	_, err = h.orchestration.RequestFullBin(id, req.PayloadCode)
	if err != nil {
		// The full is Core's to order (loader.retrieve), as the empty is: an
		// answer still coming is "sent", not a refusal.
		if writeAskPending(w, r, err) {
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeActionOK(w, r, "refreshMaterial")
}

// apiClearLoaderHome clears a dedicated loader's home: the driver has pulled
// the full, then tapped. It is one request to Core (Engine.ClearLoaderHome),
// which makes the checks, records the zero and authors whatever moves the
// partial home. Recorded, the answer is 200 with the board's one sentence for
// what Core did (engine.HomeClearTrade when two robots trade the bins), the
// board's success toast. Core's one-live-clear refusal is 409 with its sentence, shown
// in place of the confirm's buttons; a node Core cannot clear is 400; any
// other failure reaching Core is 502. It reads no body.
func (h *Handlers) apiClearLoaderHome(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	sentence, err := h.orchestration.ClearLoaderHome(id)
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
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok", "message": sentence}, "refreshMaterial")
}

func (h *Handlers) apiGetMarketBins(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	bins, err := h.orchestration.FetchMarketBins(id)
	if err != nil {
		writeRefusal(w, http.StatusBadRequest, err)
		return
	}
	if bins == nil {
		bins = []engine.MarketBinInfo{}
	}
	writeJSON(w, bins)
}

func (h *Handlers) apiPullFromMarket(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	var req struct {
		SourceCoreName string `json:"source_core_node"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if h.refusePicked(w, pickedNode{domain.RoutingRoleSource, req.SourceCoreName}) {
		return
	}
	if err := h.orchestration.PullFromMarket(id, req.SourceCoreName); err != nil {
		writeRefusal(w, http.StatusBadRequest, err)
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshMaterial")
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
		BinTypeCode string `json:"bin_type_code"`
		// Unload is the second tap on a partial Core holds in its home.
		Unload bool `json:"unload"`
		Layers *int `json:"layers"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if err := h.orchestration.ClearBin(id, body.BinTypeCode, body.Unload, body.Layers); err != nil {
		if writeAskPending(w, r, err) {
			return
		}
		writeRefusal(w, http.StatusBadRequest, err)
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshMaterial")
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
		ActualUOP int    `json:"actual_uop"`
		Actor     string `json:"actor"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	actor := body.Actor
	if actor == "" {
		actor = "operator"
	}
	if err := h.orchestration.RecordBinCount(id, body.ActualUOP, actor); err != nil {
		if writeAskPending(w, r, err) {
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshMaterial")
}

func (h *Handlers) apiPushEmptyOut(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	if err := h.orchestration.PushEmptyOut(id); err != nil {
		writeRefusal(w, http.StatusBadRequest, err)
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshMaterial")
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

// apiPushBin releases a held cart: the bin hold's push (bin.push). The
// body carries the bin; the node in the path is the tile the tap came from -
// the push is the bin's, but the redraw scope is the tile's. An ask Core has
// not answered within the tap's wait is "sent" (writeAskPending), as at every
// other ask's door. PIN: TestOperatorStations_APendingPushBinIsHeldAsAnAsk
func (h *Handlers) apiPushBin(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil || id == 0 {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	var req struct {
		BinID int64 `json:"bin_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.BinID == 0 {
		writeError(w, http.StatusBadRequest, "bin_id is required")
		return
	}
	if err := h.orchestration.PushBin(req.BinID); err != nil {
		if writeAskPending(w, r, err) {
			return
		}
		writeRefusal(w, http.StatusBadRequest, err)
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshMaterial")
}
