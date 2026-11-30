// The parts table: a part number and the cat id a PLC declares for it.

package www

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
)

// apiGetPart answers "do we already know this part number, and what is its cat
// id?", the one piece of recall the payloads form does. It is a lookup, not a
// picker: a person typing a part number states a fact, and a list to choose
// from puts the wrong neighbour one keystroke away; if shingo has seen the
// number, the cat id fills itself in. 404 is a normal answer, meaning a new
// part: the payloads page is where a part is originated.
func (h *Handlers) apiGetPart(w http.ResponseWriter, r *http.Request) {
	number := strings.TrimSpace(r.URL.Query().Get("part_number"))
	if number == "" {
		h.jsonError(w, "part_number is required", http.StatusBadRequest)
		return
	}
	part, err := h.engine.PayloadService().GetPart(number)
	if errors.Is(err, sql.ErrNoRows) {
		h.jsonError(w, "no part "+number, http.StatusNotFound)
		return
	}
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, part)
}

// apiListParts returns every part with both of its names.
func (h *Handlers) apiListParts(w http.ResponseWriter, r *http.Request) {
	parts, err := h.engine.PayloadService().ListParts()
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, parts)
}

// apiSetPartCATID records a part's controls identity, overwriting what is
// there. This is the answer to the conflict prompt — "yes, same part, the new
// one is right" — and it is a separate, explicit call for that reason: an
// ordinary manifest save REFUSES the change rather than making it, so nothing
// rewrites a part's controls identity as a side effect of editing a payload.
func (h *Handlers) apiSetPartCATID(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PartNumber string `json:"part_number"`
		CATID      string `json:"catid"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.PartNumber) == "" {
		h.jsonError(w, "part_number is required", http.StatusBadRequest)
		return
	}
	if err := h.engine.PayloadService().SetPartCATID(req.PartNumber, strings.TrimSpace(req.CATID)); err != nil {
		h.jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	h.jsonSuccess(w)
}
