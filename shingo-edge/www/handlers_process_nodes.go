// handlers_process_nodes.go — process-node CRUD endpoints. Process
// nodes are the physical-floor positions a station claims; CRUD lives
// separately from the station handlers so the file names match what
// they manage.

package www

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"shingoedge/domain"
)

// writeNodeWriteError maps a failed process-node write to a status. A Core
// node is one process_nodes row per process (the database's unique index on
// process_id and core_node_name: each extra row counts every stroke again), so
// mapping a node already mapped is refused there; it is the caller's mistake,
// so it answers 409 with a sentence an admin can act on, not a 500 with raw
// SQLite.
// PIN: TestProcessNodeWrite_ACoreNodeMappedTwiceIsAConflict
func writeNodeWriteError(w http.ResponseWriter, in domain.NodeInput, err error) {
	if strings.Contains(err.Error(), "idx_process_nodes_process_core_name") ||
		(strings.Contains(err.Error(), "UNIQUE constraint failed") && strings.Contains(err.Error(), "core_node_name")) {
		writeError(w, http.StatusConflict,
			"Core node "+in.CoreNodeName+" is already mapped to a process node in this process. "+
				"A Core node belongs to one process node — move the existing one to this station instead of adding a second.")
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}

func (h *Handlers) apiListConfiguredProcessNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := h.engine.ProcessService().ListNodes()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, nodes)
}

func (h *Handlers) apiListConfiguredProcessNodesByStation(w http.ResponseWriter, r *http.Request) {
	stationID, err := parseID(r, "stationID")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid station id")
		return
	}
	nodes, err := h.engine.ProcessService().ListNodesByStation(stationID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, nodes)
}

func (h *Handlers) apiCreateProcessNode(w http.ResponseWriter, r *http.Request) {
	var in domain.NodeInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if msg, unknown := h.coreNodeNameIsUnknown(in.CoreNodeName); unknown {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	id, err := h.engine.ProcessService().CreateNode(in)
	if err != nil {
		writeNodeWriteError(w, in, err)
		return
	}
	_, _ = h.engine.ProcessService().EnsureNodeRuntime(id)
	writeJSON(w, map[string]int64{"id": id})
}

func (h *Handlers) apiUpdateProcessNode(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	var in domain.NodeInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if msg, unknown := h.coreNodeNameIsUnknown(in.CoreNodeName); unknown {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if err := h.engine.ProcessService().UpdateNode(id, in); err != nil {
		writeNodeWriteError(w, in, err)
		return
	}
	writeJSON(w, map[string]string{"status": "ok"})
}

// apiProcessNodeCurtainSetting writes one node's FG light-curtain interlock
// settings: the toggle, the PLC/tag pointers, and safe_value, the tag reading
// that allows a release. safe_value is true, false, or null/absent for "not
// chosen"; an enabled interlock with no chosen value, or with a pointer
// missing, is refused (processes.SetNodeCurtain) - which value means
// "released" is a site fact, and a default would invert the gate wherever it
// guessed wrong.
func (h *Handlers) apiProcessNodeCurtainSetting(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	var req struct {
		Enabled   bool   `json:"enabled"`
		PLCName   string `json:"plc_name"`
		TagName   string `json:"tag_name"`
		SafeValue *bool  `json:"safe_value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.engine.ProcessService().SetNodeCurtain(id, req.Enabled, req.PLCName, req.TagName, req.SafeValue); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "process node not found")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// coreNodeNameIsUnknown checks a core node name written on this Edge (a
// process node's core_node_name, a routing row's node) against Core's node set
// (CoreNodes): the two live in different databases, so no constraint holds the
// link, and a name that resolves nowhere surfaces later as an order that will
// not dispatch or a count written nowhere. An empty node set (Core not heard
// from: a fresh Edge, a restart, a Kafka gap) skips the check and logs that it
// did, since refusing setup then is worse; a non-empty set without the name
// refuses with the sentence. A group child sent as "Group.CHILD" also matches
// by its bare name, as the runtime keys it (bareNodeName).
func (h *Handlers) coreNodeNameIsUnknown(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false // the empty-name case belongs to the store's own validation
	}
	known := h.engine.CoreNodes()
	if len(known) == 0 {
		log.Printf("process-node write: core node list is EMPTY, so %q could not be checked against "+
			"Core's plant — allowing. This is not a pass: Core has not been heard from.", name)
		return "", false
	}
	if _, ok := known[name]; ok {
		return "", false
	}
	// Group children arrive as "Group.CHILD"; the runtime keys on the bare name.
	for full := range known {
		if i := strings.LastIndex(full, "."); i >= 0 && full[i+1:] == name {
			return "", false
		}
	}
	return fmt.Sprintf(
		"core node %q does not exist on Core (%d nodes known). A process_node's core_node_name is a "+
			"pointer at a node Core owns; a name that resolves to nothing is stored happily and "+
			"discovered later as an order that will not dispatch or a count written nowhere. Check "+
			"the spelling against the node picker, or sync nodes if Core has just been reconfigured.",
		name, len(known)), true
}
