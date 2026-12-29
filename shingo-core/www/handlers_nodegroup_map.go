package www

import (
	"net/http"

	"shingocore/service"
)

// apiNodeGroupWaitSpots answers the waiting-spot picker: every map point, each
// greyed with the reason it cannot be one of the group's waiting spots given
// the spots already picked (scenerow Scene.Candidates). lanes, when sent, is
// the layout the pop-up proposes; absent, the group's stored lanes are read.
// PIN: TestApiNodeGroupWaitSpots_GreysTheWayInThePathAndTheLastWayOut
func (h *Handlers) apiNodeGroupWaitSpots(w http.ResponseWriter, r *http.Request) {
	var req struct {
		GroupID int64                  `json:"group_id"`
		Picked  []string               `json:"picked"`
		Lanes   []service.WaitSpotLane `json:"lanes"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.GroupID == 0 {
		h.jsonError(w, "group_id is required", http.StatusBadRequest)
		return
	}
	ans, err := h.engine.NodeService().WaitSpotCandidates(req.GroupID, req.Picked, req.Lanes)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	h.jsonOK(w, ans)
}
