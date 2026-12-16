package www

import (
	"fmt"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/domain"
	"shingocore/engine"
	"shingocore/service"
)

// nodeSettingWords is each setting the group settings save writes as a node
// property (resolveGroupSettings), with the values its reader takes. A key not
// listed has no reader the save knows, so it is refused rather than stored for
// nothing. The property door writes a node's own keys instead
// (propertySetKeys) and refuses these, naming this save.
// PIN: TestApiNodeGroupSettings_RefusesBeforeWriting
var nodeSettingWords = map[string][]string{
	"station_mode":                    {"all", "none", "inherit", "specific"},
	"bin_type_mode":                   {"all", "inherit", "specific"},
	binresolver.PropRetrieveAlgorithm: {binresolver.RetrieveFIFO, binresolver.RetrieveCOST, binresolver.RetrieveFAVL},
	binresolver.PropStoreAlgorithm:    {binresolver.StoreLKND, binresolver.StoreDPTH},
	binresolver.PropResolveAround:     {"on", "off"},
}

// nodeSettingRefused is why value cannot be written to the node setting key,
// or "". An empty value is unset and passes for every listed key.
func nodeSettingRefused(key, value string) string {
	words, known := nodeSettingWords[key]
	if !known {
		return fmt.Sprintf("%q is not a node setting Core reads.", key)
	}
	if words == nil || value == "" {
		return ""
	}
	for _, w := range words {
		if value == w {
			return ""
		}
	}
	return fmt.Sprintf("%q is not a %s: use %s.", value, key, orList(words))
}

func orList(words []string) string {
	if len(words) == 1 {
		return words[0]
	}
	return strings.Join(words[:len(words)-1], ", ") + " or " + words[len(words)-1]
}

// groupSettingsReq is POST /api/nodegroup/settings: the group and only the
// fields the pop-up changed, named as GET /api/nodegroup/layout's group
// (service.GroupSettings). An absent field is left as stored. Force answers
// the holds-bins confirm.
type groupSettingsReq struct {
	GroupID           int64     `json:"group_id"`
	DisplayName       *string   `json:"display_name"`
	Enabled           *bool     `json:"enabled"`
	StationMode       *string   `json:"station_mode"`
	Stations          *[]string `json:"stations"`
	BinTypeMode       *string   `json:"bin_type_mode"`
	BinTypeIDs        *[]int64  `json:"bin_type_ids"`
	RetrieveAlgorithm *string   `json:"retrieve_algorithm"`
	StoreAlgorithm    *string   `json:"store_algorithm"`
	ResolveAround     *string   `json:"resolve_around"`
	Overflow          *string   `json:"overflow"`
	Force             bool      `json:"force"`
}

// properties is the request's plain node settings, key to value, the sent ones only.
func (q groupSettingsReq) properties() map[string]string {
	out := map[string]string{}
	for key, v := range map[string]*string{
		binresolver.PropRetrieveAlgorithm: q.RetrieveAlgorithm,
		binresolver.PropStoreAlgorithm:    q.StoreAlgorithm,
		binresolver.PropResolveAround:     q.ResolveAround,
	} {
		if v != nil {
			out[key] = strings.TrimSpace(*v)
		}
	}
	return out
}

// groupSettingsWrite is what one settings save writes, resolved before
// anything is: the sent value, else the stored one where a pair is written
// together (a mode and its list).
type groupSettingsWrite struct {
	props       map[string]string
	stations    bool
	stationMode string
	stationList []string
	binTypes    bool
	binTypeMode string
	binTypeIDs  []int64
}

// apiNodeGroupSettings is the group pop-up's settings save: everything but the
// layout, the waiting spots and the kanban. It writes only what was sent, and
// asks first, so a refusal writes nothing: each setting's words
// (nodeSettingWords), the overflow (NodeService.CheckPlainOverflow), a bin-type
// save against the one-lane rule (oneLaneKept, 409), then the holds-bins confirm
// for a narrowing of bin types (409 needs_force, answered by a re-post with
// force). The writes keep today's side effects: the station
// and bin-type audit rows (auditNodeAssignments), the display name's audit,
// EventNodeUpdated. A part whose write fails does not stop the others; the
// answer is then 500 naming only the parts not saved (notSavedSentence).
// PIN: TestApiNodeGroupSettings_WritesOnlyWhatWasSent
// PIN: TestApiNodeGroupSettings_ARefusalWritesNothing
func (h *Handlers) apiNodeGroupSettings(w http.ResponseWriter, r *http.Request) {
	var req groupSettingsReq
	if !h.parseJSON(w, r, &req) {
		return
	}
	ns := h.engine.NodeService()
	g, err := ns.GetNode(req.GroupID)
	if err != nil || g == nil {
		h.jsonError(w, "group not found", http.StatusNotFound)
		return
	}
	if g.NodeTypeCode != protocol.NodeClassNGRP {
		h.jsonError(w, g.Name+" is not a node group", http.StatusBadRequest)
		return
	}
	plan, why, err := h.resolveGroupSettings(g.ID, req)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if why != "" {
		h.jsonError(w, why, http.StatusBadRequest)
		return
	}
	if plan.binTypes && !h.oneLaneKept(w, g.ID, plan) {
		return
	}
	if plan.binTypes && plan.binTypeMode == "specific" {
		guard, err := ns.CheckKanbanTypesChange(g.ID, plan.binTypeIDs, req.Force)
		if err != nil {
			h.jsonError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !h.kanbanHeld(w, guard) {
			return
		}
	}
	notSaved, refused := h.writeGroupSettings(w, r, g, req, plan)
	if refused {
		return
	}
	h.engine.EventBus().Emit(engine.Event{Type: engine.EventNodeUpdated, Payload: engine.NodeUpdatedEvent{
		NodeID: g.ID, NodeName: g.Name, Action: "updated",
	}})
	if len(notSaved) > 0 {
		h.jsonError(w, notSavedSentence(notSaved), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, map[string]bool{"ok": true})
}

// oneLaneKept asks the bin types a save would leave of the one-lane rule
// (service.CheckOneLaneOneTypeWith), before the holds-bins confirm: a save the
// rule refuses is not offered a force. ok false: the answer is written, 409 in
// the rule's words.
func (h *Handlers) oneLaneKept(w http.ResponseWriter, groupID int64, plan groupSettingsWrite) bool {
	err := h.engine.NodeService().CheckOneLaneOneTypeWith(groupID, plan.binTypeMode, plan.binTypeIDs)
	switch {
	case err == nil:
		return true
	case service.IsOneLaneOneType(err):
		h.jsonError(w, asSentence(err.Error()), http.StatusConflict)
	default:
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
	}
	return false
}

// resolveGroupSettings checks each sent value and reads the stored half of
// each pair. why is the refusal; nothing has been written.
func (h *Handlers) resolveGroupSettings(groupID int64, req groupSettingsReq) (groupSettingsWrite, string, error) {
	ns := h.engine.NodeService()
	plan := groupSettingsWrite{props: req.properties()}
	words := map[string]string{}
	for k, v := range plan.props {
		words[k] = v
	}
	if req.StationMode != nil {
		words["station_mode"] = *req.StationMode
	}
	if req.BinTypeMode != nil {
		words["bin_type_mode"] = *req.BinTypeMode
	}
	for key, v := range words {
		if why := nodeSettingRefused(key, v); why != "" {
			return plan, why, nil
		}
	}
	if req.Overflow != nil {
		why, err := ns.CheckPlainOverflow(groupID, *req.Overflow)
		if err != nil || why != "" {
			return plan, why, err
		}
	}
	if plan.stations = req.StationMode != nil || req.Stations != nil; plan.stations {
		plan.stationMode = ns.GetNodeProperty(groupID, "station_mode")
		if req.StationMode != nil {
			plan.stationMode = *req.StationMode
		}
		if req.Stations != nil {
			plan.stationList = *req.Stations
		} else {
			stored, err := ns.ListStationsForNode(groupID)
			if err != nil {
				return plan, "", fmt.Errorf("read the stored stations: %w", err)
			}
			plan.stationList = stored
		}
	}
	if plan.binTypes = req.BinTypeMode != nil || req.BinTypeIDs != nil; plan.binTypes {
		plan.binTypeMode = ns.GetNodeProperty(groupID, "bin_type_mode")
		if req.BinTypeMode != nil {
			plan.binTypeMode = *req.BinTypeMode
		}
		if req.BinTypeIDs != nil {
			plan.binTypeIDs = *req.BinTypeIDs
		} else {
			stored, err := ns.ListBinTypesForNode(groupID)
			if err != nil {
				return plan, "", fmt.Errorf("read the stored bin types: %w", err)
			}
			for _, t := range stored {
				plan.binTypeIDs = append(plan.binTypeIDs, t.ID)
			}
		}
	}
	return plan, "", nil
}

// settingLabels is the group pop-up's label for each setting the save writes
// as a node property (nodes-group.js, fld), which a part-way answer names the
// setting by: the screen's word, never its key.
// PIN: TestGroupSettingLabelsAreThePopUps
var settingLabels = map[string]string{
	binresolver.PropRetrieveAlgorithm: "Full carts out",
	binresolver.PropStoreAlgorithm:    "Putting away",
	binresolver.PropResolveAround:     "Prefer a free lane",
}

// writeGroupSettings writes what the request sent, each through the Nodes
// page's door, in this order: the display name, the switch, the stations, the
// bin types, the settings by key, the overflow. A display name it refuses is
// answered 400 before anything is written (refused). Every other part is
// written whether or not one before it failed, and notSaved names each that
// failed, in that order, by the pop-up's word for it (settingLabels): a failed
// write in plain words (notSavedClause), its error to the log; the overflow's
// rules refusing it, in their words. The stations and the bin types each write
// their mode before their list (ApplyStations, ApplyBinTypes), so a mode can
// be written when its list is not.
// PIN: TestApiNodeGroupSettings_AWriteThatFailsPartWay
func (h *Handlers) writeGroupSettings(w http.ResponseWriter, r *http.Request, g *domain.Node,
	req groupSettingsReq, plan groupSettingsWrite) (notSaved []string, refused bool) {
	ns := h.engine.NodeService()
	actor := h.kanbanActor(r)
	if req.DisplayName != nil {
		if err := ns.SetDisplayName(g.ID, *req.DisplayName, actor); err != nil {
			h.jsonError(w, err.Error(), http.StatusBadRequest)
			return nil, true
		}
	}
	failed := func(part, verb string, err error) {
		log.Printf("nodegroup settings: %s of %s not saved: %v", part, g.Name, err)
		notSaved = append(notSaved, notSavedClause(part, g.Name, verb))
	}
	if req.Enabled != nil && *req.Enabled != g.Enabled {
		g.Enabled = *req.Enabled
		if err := ns.UpdateNode(g); err != nil {
			failed("the In use switch", "was", err)
		}
	}
	before := h.nodeAssignmentSnapshot(g.ID)
	if plan.stations {
		if err := ns.ApplyStations(g.ID, plan.stationMode, plan.stationList); err != nil {
			failed("stations", "were", err)
		}
	}
	if plan.binTypes {
		if err := ns.ApplyBinTypes(g.ID, plan.binTypeMode, plan.binTypeIDs); err != nil {
			failed("bin types", "were", err)
		}
	}
	h.auditNodeAssignments(g.ID, before)
	for _, key := range slices.Sorted(maps.Keys(plan.props)) {
		if err := h.setNodePropertyAudited(g.ID, key, plan.props[key]); err != nil {
			failed("the "+settingLabels[key]+" setting", "was", err)
		}
	}
	if req.Overflow != nil {
		name := strings.TrimSpace(*req.Overflow)
		chk, err := ns.SaveKanban(service.KanbanSave{GroupNodeID: g.ID, Actor: actor, Overflow: &name})
		switch {
		case err != nil:
			failed("the overflow", "was", err)
		case chk.Err() != nil:
			notSaved = append(notSaved, fmt.Sprintf("the overflow of %s was not saved: %s", g.Name, chk.Err()))
		}
	}
	return notSaved, false
}

// notSavedClause is one part's clause in a part-way answer when its write
// failed: the part by the pop-up's word for it, and the cause in plain words.
func notSavedClause(part, group, verb string) string {
	return fmt.Sprintf("%s of %s %s not saved: the write to the database failed (Core's log says why)", part, group, verb)
}

// notSavedSentence is a settings save's answer when parts of it were not
// written (500): only those parts, never what was written; the page shows the
// door's words alone and reads the group again (nodes-group.js saveSettings,
// partway). A 4xx from the door
// is a refusal and wrote nothing. A refusal by the overflow's own save
// (SaveKanban) is one of these parts: the door asked CheckPlainOverflow before
// writing, but the parts before the overflow are written by then.
// PIN: TestApiNodeGroupSettings_AWriteThatFailsPartWay
func notSavedSentence(parts []string) string {
	s := strings.Join(parts, "; ")
	return strings.ToUpper(s[:1]) + s[1:]
}
