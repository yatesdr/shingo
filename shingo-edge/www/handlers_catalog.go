// handlers_catalog.go — read-only views of the cached Core data
// (node list, payload catalog) plus the operator-driven re-sync triggers.

package www

import (
	"net/http"

	"shingo/protocol"
)

// --- Core Nodes ---

// coreNodeRow is one row of the node list the pickers draw from. Members, on
// a group, is the plain nodes standing in it, so a positions picker takes a
// group as its nodes when picked (StationService.expandGroups at save).
// SharedLoader marks a Core-owned loader's window or position, which several
// processes may hold at once (SetNodes accepts it), so the checklist offers it
// where it greys every other node another process holds. ClaimedBy (NodeInfo's)
// is the other stations claiming the node, greyed the same way; RefusedHolder,
// the ones holding it where Core refused this station (processes-desktop.js
// refusedHolder). Group is a member's node group: a picker for a role where Core
// picks leaves members out (legExclusion), by domain.CoreNodeKinds.GroupOf.
type coreNodeRow struct {
	protocol.NodeInfo
	Members      []string `json:"members,omitempty"`
	Group        string   `json:"group,omitempty"`
	SharedLoader bool     `json:"shared_loader,omitempty"`
}

func (h *Handlers) apiGetCoreNodes(w http.ResponseWriter, r *http.Request) {
	nodes := h.engine.CoreNodes()
	stations := h.engine.StationService()
	groups := stations.GroupMembers()
	kinds := h.engine.CoreNodeKinds()
	infos := make([]coreNodeRow, 0, len(nodes))
	for _, n := range nodes {
		infos = append(infos, coreNodeRow{NodeInfo: n, Members: groups[n.Name], Group: kinds.GroupOf(n.Name),
			SharedLoader: stations.LoaderHolds(n.Name)})
	}
	writeJSON(w, infos)
}

func (h *Handlers) apiSyncCoreNodes(w http.ResponseWriter, r *http.Request) {
	if err := h.orchestration.RequestNodeSync(); err != nil {
		writeSyncNotSent(w, "node list request", err)
		return
	}
	writeJSON(w, map[string]string{"status": "ok"})
}

// writeSyncNotSent refuses a Sync whose ask was not sent (503), with the
// engine's reason and then what was not sent: either no heartbeater to ask
// through yet (main.go wires the syncs in setupKafkaSubscribers once
// messaging connects, never on an Edge with no broker), or Kafka did not take
// the one send a press makes. Neither answers ok.
// PIN: TestApiConfig_SyncBeforeTheSyncsAreWired
// PIN: TestHeartbeater_ASyncPressSendsOnceAndAnswersWhetherKafkaTookIt
func writeSyncNotSent(w http.ResponseWriter, what string, err error) {
	writeError(w, http.StatusServiceUnavailable, err.Error()+": no "+what+" sent")
}

func (h *Handlers) apiListPayloadCatalog(w http.ResponseWriter, r *http.Request) {
	entries, err := h.engine.CatalogService().List()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, entries)
}

func (h *Handlers) apiSyncPayloadCatalog(w http.ResponseWriter, r *http.Request) {
	if err := h.orchestration.RequestCatalogSync(); err != nil {
		writeSyncNotSent(w, "catalog request", err)
		return
	}
	writeJSON(w, map[string]string{"status": "ok"})
}
