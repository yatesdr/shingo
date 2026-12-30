// handlers_processes.go — process CRUD plus the active-style flip and
// per-process style list. SetActiveStyle lives here (rather than with
// styles) because it mutates the process row.

package www

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/service"
)

// --- Processes Admin ---

// processListRow is the list's row shape: the process plus what the list
// DERIVES for it — its quality-containment state, its curtained nodes, and
// whether Core runs its boards. Embedded, so the JSON stays flat and every
// existing consumer reads it unchanged. The containment state is derived
// from the claims, not stored on the process — the claim is the one source
// of truth and the divert reads it; those two fields are the settings
// draft's read.
type processListRow struct {
	domain.Process
	QualityHoldEnabled     bool   `json:"quality_hold_enabled"`
	QualityHoldDestination string `json:"quality_hold_destination"`
	// CurtainNodes names the process's live nodes whose curtain interlock is
	// on. The interlock is configured per node; this is the list's summary.
	CurtainNodes []string `json:"curtain_nodes,omitempty"`
	// CoreBoards is true when Core runs this process's boards: it has a
	// position and every position is a Core loader's window
	// (StationService.CoreBoardProcesses) — a loader's or unloader's
	// process, whose setup is Core's loader settings, not styles here.
	// On the row whether true or false, so a reader never has to tell
	// "false" from "not sent".
	CoreBoards bool `json:"core_boards"`
	// CoreAdded and CoreRemoved are what Core changed on such a process's
	// loaders that its screens do not show (StationService.CoreLoaderChanges):
	// a window no screen has taken, a position no loader holds any more. The
	// page says each as one line, with the way onto the screen or off it.
	CoreAdded   []string `json:"core_added,omitempty"`
	CoreRemoved []string `json:"core_removed,omitempty"`
	// CoreKept is the removed positions a running order keeps on their
	// screen until it ends; the page says why they are still there.
	CoreKept []string `json:"core_kept,omitempty"`
	// CoreLoaders is which Edge Core names for each loader the process
	// works (this Edge, another, or none picked), one line each.
	CoreLoaders []service.CoreLoaderPick `json:"core_loaders,omitempty"`
}

// processListRows is every process as the list draws it. The page's first
// paint (handleProcesses) and /api/processes both serve it, so the Curtain
// column and Settings' Quality hold read the same on first load as after a
// re-read.
func (h *Handlers) processListRows() ([]processListRow, error) {
	processes, err := h.engine.ProcessService().List()
	if err != nil {
		return nil, err
	}
	states, err := h.engine.ProcessService().ContainmentStates()
	if err != nil {
		return nil, err
	}
	// ONE READ of every live position answers both columns: the curtains and
	// whether Core runs the process's boards.
	nodes, err := h.engine.ProcessService().ListNodes()
	if err != nil {
		return nil, err
	}
	curtained := service.CurtainedNodeNames(nodes)
	// The screens that name a loader: a loader's process keeps its page when
	// every window has come off it (Core moved the loader, or removed them).
	links, err := h.engine.StationService().ScreenLoaderLinks()
	if err != nil {
		return nil, err
	}
	coreBoards := h.engine.StationService().CoreBoardProcesses(nodes, links)
	coreChanges := h.engine.StationService().CoreLoaderChanges(nodes, coreBoards, links)
	rows := make([]processListRow, len(processes))
	for i, p := range processes {
		rows[i] = processListRow{Process: p}
		if dest, ok := states[p.ID]; ok {
			rows[i].QualityHoldEnabled = true
			rows[i].QualityHoldDestination = dest
		}
		rows[i].CurtainNodes = curtained[p.ID]
		rows[i].CoreBoards = coreBoards[p.ID]
		rows[i].CoreAdded = coreChanges[p.ID].Added
		rows[i].CoreRemoved = coreChanges[p.ID].Removed
		rows[i].CoreKept = coreChanges[p.ID].Kept
		rows[i].CoreLoaders = coreChanges[p.ID].Loaders
	}
	return rows, nil
}

func (h *Handlers) apiListProcesses(w http.ResponseWriter, r *http.Request) {
	rows, err := h.processListRows()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, rows)
}

// apiProcessContainmentSetting is the settings toggle's write: stamp or clear
// the containment destination on every live style's produce claims of the
// process. The claim stays the storage (the divert reads it); this endpoint
// is the batch editor. Fires the coalesced Core spec sync on any change.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (h *Handlers) apiProcessContainmentSetting(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	var req struct {
		Enabled     bool   `json:"enabled"`
		Destination string `json:"destination"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Enabled && strings.TrimSpace(req.Destination) == "" {
		writeError(w, http.StatusBadRequest, "a containment destination is required when the hold is enabled")
		return
	}
	by := ""
	if u, ok := h.sessions.getUser(r); ok {
		by = u
	}
	if by == "" {
		by = "admin"
	}
	if err := h.engine.ProcessService().SetContainment(h.coreNodeKinds(), processID, req.Enabled, req.Destination, by); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.requestSpecChangePublish(processID)
	writeJSON(w, map[string]bool{"ok": true})
}

// writeNameTaken answers a create or rename to a name another process holds:
// 409, in plain words, and as the name field's error ("errors", the shape
// handlers_config_save answers and shared/http.js reads as fieldErrors) so a
// page draws it on that field.
func writeNameTaken(w http.ResponseWriter, name string) {
	msg := `another process is already called "` + name + `"`
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	json.NewEncoder(w).Encode(map[string]any{"error": msg, "errors": map[string]string{"name": msg}})
}

func (h *Handlers) apiCreateProcess(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name              string `json:"name"`
		Description       string `json:"description"`
		CounterPLCName    string `json:"counter_plc_name"`
		CounterTagName    string `json:"counter_tag_name"`
		CounterEnabled    bool   `json:"counter_enabled"`
		ChangeoverAutoArm string `json:"changeover_auto_arm"`
		GroupID           *int64 `json:"group_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	// Validate group_id before any writes — a stale page can carry a
	// group_id whose group was deleted in another tab, and with FKs off
	// the SetGroupID call would otherwise write a group that does not
	// exist.
	if req.GroupID != nil && *req.GroupID > 0 {
		if err := h.validateGroupID(req.GroupID); err != nil {
			if errors.Is(err, errUnknownGroupID) {
				writeError(w, http.StatusBadRequest, err.Error())
			} else {
				writeError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
	}
	id, err := h.engine.ProcessService().Create(req.Name, req.Description, req.CounterPLCName, req.CounterTagName, req.CounterEnabled)
	if errors.Is(err, service.ErrProcessNameTaken) {
		writeNameTaken(w, req.Name)
		return
	}
	if errors.Is(err, service.ErrCounterTaken) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Persist the 3-value CATID auto-arm mode (default 'auto'). Separate setter so
	// the mode threads through without expanding the Create positional signature.
	if err := h.engine.ProcessService().SetChangeoverAutoArm(id, req.ChangeoverAutoArm); err != nil {
		log.Printf("set changeover_auto_arm on new process %d: %v", id, err)
	}
	// Assign to a group if one was selected (optional — nil = Ungrouped).
	if req.GroupID != nil && *req.GroupID > 0 {
		if err := h.engine.ProcessService().SetGroupID(id, req.GroupID); err != nil {
			log.Printf("set group_id on new process %d: %v", id, err)
		}
	}
	h.requestBackup("process-created")
	writeJSON(w, map[string]int64{"id": id})
}

func (h *Handlers) apiUpdateProcess(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid ID")
		return
	}
	var req struct {
		Name              string `json:"name"`
		Description       string `json:"description"`
		CounterPLCName    string `json:"counter_plc_name"`
		CounterTagName    string `json:"counter_tag_name"`
		CounterEnabled    bool   `json:"counter_enabled"`
		IdentityTagName   string `json:"identity_tag_name"`
		IdentityNone      bool   `json:"identity_none"`
		ChangeoverAutoArm string `json:"changeover_auto_arm"`
		GroupID           *int64 `json:"group_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	// Validate group_id before any writes — see apiCreateProcess for the
	// orphan-id rationale.
	var gid *int64
	if req.GroupID != nil && *req.GroupID > 0 {
		gid = req.GroupID
	}
	if err := h.validateGroupID(gid); err != nil {
		if errors.Is(err, errUnknownGroupID) {
			writeError(w, http.StatusBadRequest, err.Error())
		} else {
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	// A TAKEN NAME BEFORE ANY WRITE: the counter edit below lands first, so
	// the name's UNIQUE refusal alone would leave it written and the name not.
	if taken, err := h.engine.ProcessService().NameTaken(req.Name, id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	} else if taken {
		writeNameTaken(w, req.Name)
		return
	}
	// The counter and identity first: the engine refuses a re-point while a
	// changeover is open, and a refused save writes nothing. Blank names stop
	// the count, and it re-primes the CATID monitor when the identity tag moved
	// — no restart.
	if err := h.orchestration.EditProcessCounter(id, domain.ProcessCounterEdit{
		PLCName: req.CounterPLCName, TagName: req.CounterTagName, Enabled: req.CounterEnabled,
		IdentityTagName: req.IdentityTagName, IdentityNone: req.IdentityNone,
	}); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, engine.ErrChangeoverActive) {
			status = http.StatusConflict
		}
		writeError(w, status, err.Error())
		return
	}
	if err := h.engine.ProcessService().Update(id, req.Name, req.Description); err != nil {
		if errors.Is(err, service.ErrProcessNameTaken) {
			writeNameTaken(w, req.Name)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Persist the 3-value CATID auto-arm mode alongside the counter-config edit.
	if err := h.engine.ProcessService().SetChangeoverAutoArm(id, req.ChangeoverAutoArm); err != nil {
		log.Printf("set changeover_auto_arm on process %d: %v", id, err)
	}
	// Update group assignment. req.GroupID == nil means "Ungrouped" (clear
	// the FK); a positive value means "assign to that group". It is written on
	// every save, so the settings' group picker can ungroup.
	if err := h.engine.ProcessService().SetGroupID(id, gid); err != nil {
		log.Printf("set group_id on process %d: %v", id, err)
	}
	h.requestBackup("process-updated")
	writeJSON(w, map[string]string{"status": "ok"})
}

// apiRepointProcessCounter moves the process's counter to tag_name on the
// same PLC, keeping its enabled flag and its identity settings: the strip's
// click on a slot the PLC counts on. It is the counter edit (refused while a
// changeover is open, the tag's read checked, the point re-seeded, the CATID
// monitor re-primed on the identity derived from the new slot).
func (h *Handlers) apiRepointProcessCounter(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid ID")
		return
	}
	var req struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.TagName) == "" {
		writeError(w, http.StatusBadRequest, "tag_name is required")
		return
	}
	list, err := h.engine.ProcessService().List()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	found := -1
	for i := range list {
		if list[i].ID == id {
			found = i
		}
	}
	if found < 0 {
		writeError(w, http.StatusNotFound, "no such process")
		return
	}
	p := list[found]
	if p.CounterPLCName == "" {
		writeError(w, http.StatusBadRequest, p.Name+" has no counter PLC; a slot is a tag on the counter's PLC")
		return
	}
	if err := h.orchestration.EditProcessCounter(id, domain.ProcessCounterEdit{
		PLCName: p.CounterPLCName, TagName: req.TagName, Enabled: p.CounterEnabled,
		IdentityTagName: p.IdentityTagName, IdentityNone: p.IdentityNone,
	}); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, engine.ErrChangeoverActive) {
			status = http.StatusConflict
		}
		writeError(w, status, err.Error())
		return
	}
	h.requestBackup("process-counter-repointed")
	writeJSON(w, map[string]string{"status": "ok"})
}

func (h *Handlers) apiDeleteProcess(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid ID")
		return
	}
	// h.orchestration, not the process service: deleting a process has to close
	// the demand episodes it owns before the row goes, or Core is never told
	// they closed. That composition lives on the engine (engine/process_delete.go)
	// because the close writer does, and this handler does not orchestrate it —
	// it calls the one verb.
	if err := h.orchestration.DeleteProcess(id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.requestBackup("process-deleted")
	writeJSON(w, map[string]string{"status": "ok"})
}

func (h *Handlers) apiSetActiveStyle(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid ID")
		return
	}
	var req struct {
		StyleID *int64 `json:"style_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// The engine dispatches the switch by the process's changeover state
	// (admin_style_switch.go). A switch refused because of that state is a
	// conflict, not a fault.
	if err := h.orchestration.SetProcessActiveStyle(id, req.StyleID); err != nil {
		status := http.StatusInternalServerError
		var refused *engine.SwitchRefused
		if errors.As(err, &refused) {
			status = http.StatusConflict
		}
		writeError(w, status, err.Error())
		return
	}
	h.requestBackup("active-style-updated")
	writeJSON(w, map[string]string{"status": "ok"})
}

func (h *Handlers) apiListProcessStyles(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid ID")
		return
	}
	styles, err := h.engine.StyleService().ListByProcess(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, styles)
}
