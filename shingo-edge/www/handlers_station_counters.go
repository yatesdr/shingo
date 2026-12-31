package www

import (
	"encoding/json"
	"errors"
	"net/http"

	"shingoedge/domain"
	"shingoedge/engine"
)

// handlers_station_counters.go — the station counters and "counted at" (admin).

// writeStationCounterError answers a refusal 400 with its sentence, and any
// other failure 500.
func writeStationCounterError(w http.ResponseWriter, err error) {
	if r, ok := errors.AsType[*engine.StationCounterRefused](err); ok {
		writeError(w, http.StatusBadRequest, r.Sentence)
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}

// stationCounterRequest is a station counter's save: its label, its PLC, its
// tag, and its optional second tag on the same PLC (the counter counts the two
// tags' sum). A plc_name left out or "" is the production counter's on a
// create and the counter's own on an update, which may name no other; a
// tag_name_2 left out of an update keeps the second tag and "" removes it.
type stationCounterRequest struct {
	Label    string  `json:"label"`
	PLCName  string  `json:"plc_name"`
	TagName  string  `json:"tag_name"`
	TagName2 *string `json:"tag_name_2"`
}

// tag2 is the request's second tag for a create: none when left out.
func (r stationCounterRequest) tag2() string {
	if r.TagName2 == nil {
		return ""
	}
	return *r.TagName2
}

func (h *Handlers) apiListStationCounters(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	list, err := h.orchestration.ListStationCounters(processID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, list)
}

func (h *Handlers) apiCreateStationCounter(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	var req stationCounterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	lc, err := h.orchestration.CreateStationCounter(processID, req.Label, req.PLCName, req.TagName, req.tag2())
	if err != nil {
		writeStationCounterError(w, err)
		return
	}
	h.requestBackup("station-counter-created")
	writeJSON(w, lc)
}

func (h *Handlers) apiUpdateStationCounter(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid station counter id")
		return
	}
	var req stationCounterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.orchestration.UpdateStationCounter(id, req.Label, req.PLCName, req.TagName, req.TagName2); err != nil {
		writeStationCounterError(w, err)
		return
	}
	h.requestBackup("station-counter-updated")
	writeJSON(w, map[string]string{"status": "ok"})
}

func (h *Handlers) apiDeleteStationCounter(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid station counter id")
		return
	}
	if err := h.orchestration.DeleteStationCounter(id); err != nil {
		writeStationCounterError(w, err)
		return
	}
	h.requestBackup("station-counter-deleted")
	writeJSON(w, map[string]string{"status": "ok"})
}

// apiCountingSlots is the setup page's Counting block's MES slots, as the slot
// watch last read them: {"slots": [...]}.
func (h *Handlers) apiCountingSlots(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	slots, err := h.orchestration.CountingSlots(processID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"slots": slots})
}

// apiStationCountables is the station card's dry run on every live position of
// a process, in one read: {"<position id>": {"countable": true, "refusal": ""}},
// or countable false with the refusal's sentence. It binds nothing.
func (h *Handlers) apiStationCountables(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	verdicts, err := h.orchestration.StationCountables(processID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	type verdict struct {
		Countable bool   `json:"countable"`
		Refusal   string `json:"refusal"`
	}
	out := make(map[int64]verdict, len(verdicts))
	for id, v := range verdicts {
		var refusal *engine.StationCounterRefused
		switch {
		case v == nil:
			out[id] = verdict{Countable: true}
		case errors.As(v, &refusal):
			out[id] = verdict{Refusal: refusal.Sentence}
		default:
			writeError(w, http.StatusInternalServerError, v.Error())
			return
		}
	}
	writeJSON(w, out)
}

// apiSetCountedAt is Position settings' Counted at save: every binding it
// changed, in one write, {"bindings": [{"node_id": …, "line_counter_id": …}]}
// (line_counter_id null: back to the production counter). All or nothing: a
// refused binding is a 400 with its sentence, and binds none.
func (h *Handlers) apiSetCountedAt(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	var req struct {
		Bindings []struct {
			NodeID        int64  `json:"node_id"`
			LineCounterID *int64 `json:"line_counter_id"`
		} `json:"bindings"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	bindings := make([]domain.NodeCounter, 0, len(req.Bindings))
	for _, b := range req.Bindings {
		bindings = append(bindings, domain.NodeCounter{NodeID: b.NodeID, CounterID: b.LineCounterID})
	}
	if err := h.orchestration.SetCountedAtMany(processID, bindings); err != nil {
		writeStationCounterError(w, err)
		return
	}
	h.requestBackup("counted-at")
	writeJSON(w, map[string]string{"status": "ok"})
}
