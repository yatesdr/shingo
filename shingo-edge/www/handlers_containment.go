package www

// handlers_containment.go — the Edge side of quality containment. The page is
// a shop-floor screen (public, like the stations) rendering the Edge's held
// copy of Core's containment feed (LocalContainment): the held bins, and what
// stands on each route this Edge's claims declare, with the three verbs:
//
//	Verify Good  — a bin at a containment node, verified, walks to its
//	               claim's ordinary outbound (the FG drop). Per bin.
//	Unhold       — a held bin's marker comes off, with no move: a stray's, or
//	               one Core's carrier rule held. It needs no route.
//	Recall       — a contained payload's bins still sitting at their FG
//	               outbound nodes walk into containment. Covers what landed
//	               at FG before/while the flag flipped (in-transit bins land
//	               at FG by design; recall is the mop).
//
// Rendering makes no call to Core, and nothing is blanked for being old: a
// copy that is old (corecopy.CurrentAt) shows "as of HH:MM". The page reloads on
// the SSE `containment` event. Core decides on each Verify Good and Recall, and
// the row says that one waits for it, or was refused (engine/order_buttons.go).

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"shingo/protocol"
	"shingoedge/corecopy"
	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/orders"
)

// The page's lines for a missing copy: with nothing held, no snapshot has
// arrived yet (every Core at or above protocol.FloorCore sends the feed), and
// for a copy whose times are unknown.
const (
	containmentNoData   = "No data from Core yet"
	containmentAsOfZero = "an unknown time"
)

// containmentFlagRow and containmentHeldRow are the feed's rows as the page and
// its JSON twin render them: the times as the RFC 3339 text Core's JSON
// carries, and "" for none.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
type containmentFlagRow struct {
	PayloadCode   string `json:"payload_code"`
	Active        bool   `json:"active"`
	Reason        string `json:"reason"`
	ActivatedBy   string `json:"activated_by"`
	ActivatedAt   string `json:"activated_at"`
	DeactivatedBy string `json:"deactivated_by"`
	DeactivatedAt string `json:"deactivated_at"`
	// Moves is each bin of a recall of the part that Core has not answered for,
	// or refused.
	Moves []containmentMove `json:"moves,omitempty"`
}

type containmentHeldRow struct {
	BinID       int64  `json:"bin_id"`
	Label       string `json:"label"`
	PayloadCode string `json:"payload_code"`
	NodeName    string `json:"node_name"`
	HoldBy      string `json:"hold_by"`
	HoldAt      string `json:"hold_at"`
	// Epoch is the bin's load, which UNHOLD sends with the bin and the hold.
	Epoch int64 `json:"epoch,omitempty"`
	// Press is what the row says of the last UNHOLD of the bin that Core has not
	// answered, or refused; nil for neither.
	Press *domain.TilePress `json:"press,omitempty"`
}

// containmentBin is one bin at one containment node as the page renders it —
// the feed's destination bin, named by its suffix under a group destination.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
type containmentBin struct {
	NodeName    string `json:"node_name"`
	BinID       int64  `json:"bin_id"`
	Label       string `json:"label"`
	PayloadCode string `json:"payload_code"`
	UOP         int    `json:"uop"`
	// Epoch and HoldAt are the bin's load and its hold, "" for none, which VERIFY
	// GOOD sends with the bin.
	Epoch  int64  `json:"epoch,omitempty"`
	HoldAt string `json:"hold_at,omitempty"`
	// Press is what the row says of a VERIFY GOOD of the bin that Core has not
	// answered, or refused; nil for neither.
	Press *domain.TilePress `json:"press,omitempty"`
}

// containmentMove is a bin whose order a button of this page sent and Core has not
// taken, or refused, with what the page says of it.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
type containmentMove struct {
	Button      string            `json:"button"`
	Node        string            `json:"node"`
	BinID       int64             `json:"bin_id"`
	Label       string            `json:"label"`
	PayloadCode string            `json:"payload_code"`
	Press       *domain.TilePress `json:"press"`
}

// containmentSection is one containment node's render block: the node, the
// outbound a verified bin walks to (from the section's claims — refused
// ambiguous at the release verb, so the page shows the disagreement), and the
// bins standing there. For a GROUP destination the children render beside the
// group name (the parenthetical) and the bins read across the children —
// Core's group node has no bins of its own.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
type containmentSection struct {
	NodeName  string           `json:"node_name"`
	Children  []string         `json:"children,omitempty"`
	Outbounds []string         `json:"outbounds"`
	Bins      []containmentBin `json:"bins"`
}

// containmentView is everything the page and its JSON twin render.
type containmentView struct {
	Flags    []containmentFlagRow
	HeldBins []containmentHeldRow
	Sections []containmentSection
	// Moves is those that no row of the page is about any more: the bin has left
	// its spot, or the part is no longer contained.
	Moves []containmentMove
	// AsOf is the plant-time HH:MM the held copy was last current at, set
	// only when it is old (corecopy.CurrentAt).
	AsOf string
	// Notice replaces the flags and held bins when nothing is held.
	Notice string
}

func (h *Handlers) handleContainmentPage(w http.ResponseWriter, r *http.Request) {
	v, err := h.containmentPicture()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.renderTemplate(w, r, "containment.html", map[string]any{
		"Page":        "containment",
		"Containment": v.Flags,
		"Sections":    v.Sections,
		"HeldBins":    v.HeldBins,
		"Moves":       v.Moves,
		"AsOf":        v.AsOf,
		"Notice":      v.Notice,
	})
}

// apiGetContainmentState is the page's JSON twin, the same picture for a
// poller; no page in the tree reads it (the page reloads on the SSE
// containment event). "as_of", "notice" and "moves" appear only when set.
func (h *Handlers) apiGetContainmentState(w http.ResponseWriter, r *http.Request) {
	v, err := h.containmentPicture()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	body := map[string]any{"containment": v.Flags, "sections": v.Sections, "held_bins": v.HeldBins}
	if len(v.Moves) > 0 {
		body["moves"] = v.Moves
	}
	if v.AsOf != "" {
		body["as_of"] = v.AsOf
	}
	if v.Notice != "" {
		body["notice"] = v.Notice
	}
	writeJSON(w, body)
}

// containmentPicture assembles everything the page renders from the held copy
// of Core's containment feed and this Edge's own claims that declare a
// containment route, grouped per destination. No call to Core.
func (h *Handlers) containmentPicture() (containmentView, error) {
	var v containmentView
	claimRows, err := h.engine.StyleService().ListContainmentClaims()
	if err != nil {
		return v, err
	}
	dests := map[string]protocol.ContainmentDestination{}
	if state, held := h.engine.LocalContainment(); held {
		v.Flags = containmentFlagRows(state.Containment)
		v.HeldBins = containmentHeldRows(state.HeldBins, state.Presses)
		for _, d := range state.Destinations {
			dests[d.Node] = d
		}
		v.AsOf = containmentAsOf(state, time.Now())
	} else {
		v.Notice = containmentNoData
	}
	v.Sections = containmentSections(claimRows, dests)
	moves, err := h.containmentMoves(claimRows, dests)
	if err != nil {
		return v, err
	}
	for _, m := range moves {
		if !v.placeMove(m) {
			v.Moves = append(v.Moves, m)
		}
	}
	return v, nil
}

// placeMove puts m on the row it was pressed on: a VERIFY GOOD's bin's, or a
// recall's part's while it is contained. False when the page has no such row.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (v *containmentView) placeMove(m containmentMove) bool {
	if m.Button == domain.ButtonRecall {
		for i := range v.Flags {
			if f := &v.Flags[i]; f.Active && f.PayloadCode == m.PayloadCode {
				f.Moves = append(f.Moves, m)
				return true
			}
		}
		return false
	}
	for i := range v.Sections {
		for j := range v.Sections[i].Bins {
			if b := &v.Sections[i].Bins[j]; b.BinID == m.BinID {
				b.Press = m.Press
				return true
			}
		}
	}
	return false
}

// containmentMoves is this page's two buttons' orders that Core has not taken,
// from the station's own rows, and those it refused, from the engine.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (h *Handlers) containmentMoves(claims []domain.NodeClaim, dests map[string]protocol.ContainmentDestination) ([]containmentMove, error) {
	live, err := h.engine.OrderService().ListActive()
	if err != nil {
		return nil, err
	}
	kids := make(map[string][]string, len(dests))
	for name, d := range dests {
		kids[name] = d.Children
	}
	has, bins := destinationHas(kids), h.engine.LocalNodeBins().Rows
	var out []containmentMove
	add := func(m containmentMove) {
		if m.Button != domain.ButtonRecall && m.Button != domain.ButtonVerifyGood {
			return // a station's
		}
		if b := bins[m.Node]; b.BinID == m.BinID {
			m.Label = b.BinLabel
		}
		out = append(out, m)
	}
	for i := range live {
		o := &live[i]
		if o.BinID == nil || !o.AwaitsCore() {
			continue
		}
		button := domain.QualityButton(o, claims, has)
		add(containmentMove{Button: button, Node: o.SourceNode, BinID: *o.BinID, PayloadCode: o.PayloadCode,
			Press: &domain.TilePress{Text: domain.PressWaits(button, o.CreatedAt)}})
	}
	if state, held := h.engine.LocalContainment(); held {
		for _, r := range state.Refused {
			add(containmentMove{Button: r.Button, Node: r.Node, BinID: r.BinID, PayloadCode: r.PayloadCode, Press: &r.Says})
		}
	}
	return out, nil
}

// containmentSections groups the claims per destination, in claim order, with
// each destination's outbounds from the claims and its children and bins from
// the feed. Children render by SUFFIX only (the model names group children
// "Group.Child"; the prefix is the parent's, printed beside them already).
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func containmentSections(claimRows []domain.NodeClaim, dests map[string]protocol.ContainmentDestination) []containmentSection {
	byNode := map[string]*containmentSection{}
	var order []string
	for _, c := range claimRows {
		sec, ok := byNode[c.ContainmentDestination]
		if !ok {
			sec = &containmentSection{NodeName: c.ContainmentDestination}
			byNode[c.ContainmentDestination] = sec
			order = append(order, c.ContainmentDestination)
		}
		if c.OutboundDestination != "" && !contains(sec.Outbounds, c.OutboundDestination) {
			sec.Outbounds = append(sec.Outbounds, c.OutboundDestination)
		}
	}
	sections := make([]containmentSection, 0, len(order))
	for _, name := range order {
		sec := byNode[name]
		d := dests[name]
		for _, ch := range d.Children {
			sec.Children = append(sec.Children, childDisplaySuffix(name, ch))
		}
		for _, b := range d.Bins {
			sec.Bins = append(sec.Bins, containmentBin{
				NodeName: childDisplaySuffix(name, b.Node), BinID: b.BinID,
				Label: b.Label, PayloadCode: b.PayloadCode, UOP: b.UOP, Epoch: b.Epoch, HoldAt: wireTimeText(b.HoldAt),
			})
		}
		sections = append(sections, *sec)
	}
	return sections
}

// containmentAsOf is the "as of" time for a held copy, or "" while it is
// current, by the screens' rule (corecopy.CurrentAt): a snapshot that has just
// arrived is as fresh as a confirmed one.
func containmentAsOf(st *engine.ContainmentState, now time.Time) string {
	current, old := corecopy.CurrentAt(st.ReceivedAt, st.ConfirmedAt, st.Restored, now)
	if !old {
		return ""
	}
	if current.IsZero() {
		return containmentAsOfZero
	}
	return current.In(plantLocation()).Format("15:04")
}

// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func containmentFlagRows(rows []protocol.PayloadContainmentRow) []containmentFlagRow {
	out := make([]containmentFlagRow, len(rows))
	for i, r := range rows {
		out[i] = containmentFlagRow{
			PayloadCode: r.PayloadCode, Active: r.Active, Reason: r.Reason,
			ActivatedBy: r.ActivatedBy, ActivatedAt: wireTimeText(r.ActivatedAt),
			DeactivatedBy: r.DeactivatedBy, DeactivatedAt: wireTimeText(r.DeactivatedAt),
		}
	}
	return out
}

func containmentHeldRows(rows []protocol.HeldBinRow, presses map[int64]*domain.TilePress) []containmentHeldRow {
	out := make([]containmentHeldRow, len(rows))
	for i, r := range rows {
		out[i] = containmentHeldRow{
			BinID: r.BinID, Label: r.Label, PayloadCode: r.PayloadCode,
			NodeName: r.NodeName, HoldBy: r.HoldBy, HoldAt: wireTimeText(r.HoldAt), Epoch: r.Epoch, Press: presses[r.BinID],
		}
	}
	return out
}

// wireTimeText is a time as encoding/json writes it (RFC 3339 with
// nanoseconds, in the time's own zone), "" for none.
func wireTimeText(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(time.RFC3339Nano)
}

// childDisplaySuffix renders a group child's name for a screen that already
// prints the parent: "Quality Hold.PLK_X1" beside "Quality Hold" reads as
// "PLK_X1". A child not prefixed with the parent renders verbatim.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func childDisplaySuffix(parent, child string) string {
	if prefix := parent + "."; strings.HasPrefix(child, prefix) {
		return child[len(prefix):]
	}
	return child
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// apiQualityHoldNode is the station screen's "Send to Quality Hold": the bin its
// tile drew at this produce node goes to its claim's containment destination,
// now, as a move order.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (h *Handlers) apiQualityHoldNode(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	var body struct {
		binSeen
		Actor string `json:"actor"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body) // no body at all is an old page's
	seen, err := body.drawn()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	order, err := h.orchestration.SendBinToQualityHold(id, seen, body.Actor)
	if err != nil {
		writeRefusal(w, http.StatusBadRequest, err)
		return
	}
	writeJSONWithTrigger(w, r, map[string]any{"status": "ok", "order_id": order.ID}, "refreshMaterial")
}

// apiContainmentRelease is Verify Good: one verified bin leaves containment
// for its claim's outbound.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (h *Handlers) apiContainmentRelease(w http.ResponseWriter, r *http.Request) {
	var req struct {
		binSeen
		NodeName string `json:"node_name"`
		Actor    string `json:"actor"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.NodeName = strings.TrimSpace(req.NodeName)
	seen, err := req.drawn()
	switch {
	case req.NodeName == "":
		err = errors.New("node_name is required")
	case err == nil && seen.ID == 0:
		err = errors.New("bin_id is required")
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	order, err := h.orchestration.ReleaseFromContainment(req.NodeName, seen, req.Actor)
	if err != nil {
		writeRefusal(w, http.StatusBadRequest, err)
		return
	}
	writeJSONWithTrigger(w, r, map[string]any{"status": "ok", "order_id": order.ID}, "refreshMaterial")
}

// apiContainmentUnhold clears a bin's hold marker — the stray's way out. A
// bin held while in transit, or whose containment move died unobserved,
// otherwise stays on the held list: no release path reaches it, and the
// hold's purpose (keeping it out of the ordinary flow) is served by the
// marker, not by anything that would clear it. The clear is a press on the bin
// (engine.ClearBinQualityHold), attributed to the containment screen, and the
// bin's row says that it waits for Core, or Core's refusal of it.
func (h *Handlers) apiContainmentUnhold(w http.ResponseWriter, r *http.Request) {
	var req binSeen
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	seen, err := req.drawn()
	if err == nil && seen.ID == 0 {
		err = errors.New("bin_id is required")
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	marker, ok := h.orchestration.(holdMarker)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "the hold marker cannot be cleared from here")
		return
	}
	if err := marker.ClearBinQualityHold(seen, "containment-screen"); err != nil {
		if !writeAskPending(w, r, err) {
			writeRefusal(w, http.StatusBadRequest, err)
		}
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshMaterial")
}

// apiContainmentRecall walks a contained payload's bins still at their FG
// outbound nodes into containment. Partial success is the honest shape: the
// response carries the count created AND the per-bin refusals.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (h *Handlers) apiContainmentRecall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PayloadCode string `json:"payload_code"`
		Actor       string `json:"actor"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.PayloadCode = strings.TrimSpace(req.PayloadCode)
	if req.PayloadCode == "" {
		writeError(w, http.StatusBadRequest, "payload_code is required")
		return
	}
	created, refusals, err := h.orchestration.RecallContainedPayload(req.PayloadCode, req.Actor)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSONWithTrigger(w, r, map[string]any{"status": "ok", "created": created, "refusals": refusals}, "refreshMaterial")
}

// holdMarker is what the containment screen's unhold of a bin asks of
// the engine beyond EngineOrchestration: the marker's clear, an ask to Core
// (engine.ClearBinQualityHold). Asserted, as catalogFeedClock is, so the
// orchestration interface does not widen for it.
type holdMarker interface {
	ClearBinQualityHold(seen orders.SeenBin, by string) error
}
