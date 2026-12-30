package www

import (
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/shared"
	"shingocore/dispatch"
	"shingocore/domain"
	"shingocore/engine"
	"shingocore/fleet"
	"shingocore/service"
)

func (h *Handlers) handleOrders(w http.ResponseWriter, r *http.Request) {
	view := parseOrdersView(r)
	orders, pager, err := h.listOrdersForPage(view)
	if err != nil {
		log.Printf("orders page: list orders: %v", err)
	}

	faultLines, noticeCount := h.faultLinesFor(orders)
	data := map[string]any{
		"Page":               "orders",
		"Orders":             orders,
		"OrderProcess":       h.processLabelsFor().orders(orders),
		"FilterStatus":       view.status,
		"Search":             view.filter.Search,
		"PickedIDs":          len(view.filter.IDs),
		"QueueCodeCounts":    countQueueCodes(orders),
		"QueueCodeLabels":    queueCodeLabels(),
		"FaultLines":         faultLines,
		"FaultedNoticeCount": noticeCount,
		"WaitSince":          h.waitSinceFor(orders),
		"Pager":              pager,
	}
	h.render(w, r, "orders.html", data)
}

// handleOrdersRows renders just the table rows for the current filter, from
// the partial the page renders, so the board refreshes without a reload and
// without a second copy of the row markup in JS.
//
// It reads the same query params as handleOrders, so a refresh cannot widen or
// narrow what the page shows. The search box drives it too: a keystroke
// (debounced in orders.js) puts q on the URL and asks again, so the search
// covers every order the view matches, not the rows on screen.
func (h *Handlers) handleOrdersRows(w http.ResponseWriter, r *http.Request) {
	orders, pager, err := h.listOrdersForPage(parseOrdersView(r))
	if err != nil {
		// 500, not a 200 with an empty <tbody>: this fragment replaces the
		// board's rows, so an empty body would say the plant has no orders.
		// The client keeps the rows it has on a non-2xx and logs it.
		log.Printf("orders rows: list orders: %v", err)
		http.Error(w, "could not list orders", http.StatusInternalServerError)
		return
	}
	faultLines, noticeCount := h.faultLinesFor(orders)
	tmpl, ok := h.tmpls["orders.html"]
	if !ok {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	// The notice count rides a header so the page can update its chip without a
	// second request or a JSON envelope wrapping HTML.
	w.Header().Set("X-Faulted-Notice-Count", strconv.Itoa(noticeCount))
	w.Header().Set("Cache-Control", "no-store, must-revalidate")
	shared.SetHTMLContentType(w)
	if err := tmpl.ExecuteTemplate(w, "orders-rows", map[string]any{
		"Orders":        orders,
		"OrderProcess":  h.processLabelsFor().orders(orders),
		"FaultLines":    faultLines,
		"WaitSince":     h.waitSinceFor(orders),
		"Authenticated": h.isAuthenticated(r),
		"Pager":         pager,
	}); err != nil {
		log.Printf("orders rows: %v", err)
	}
}

// ordersPageSize is how many rows one page of a paged view holds unless
// ?limit= asks for another number.
const ordersPageSize = 100

// maxPickedIDs bounds ?ids=. The Overview alert line links its stuck orders
// here; a list longer than this is not a pick, it is a view.
const maxPickedIDs = 500

// ordersView is what the board was asked to show: which orders, and which page
// of them. Parsed once, from the query string the page and its row refresh
// share.
type ordersView struct {
	status string // "" = Active, "all", or one status
	filter domain.OrderFilter
	paged  bool
	page   int
	query  url.Values
}

// parseOrdersView reads the board's query string.
//
//   - status: "" is the Active view (every non-terminal order, never paged —
//     paging the live board would hide orders that are moving), "all" is every
//     order, anything else one status. The last two are paged.
//   - ids: exactly these orders, whatever their status now. It replaces the
//     status view: an order the alert line named that has since finished is
//     still the order you clicked through to see.
//   - q: a substring over what a row prints, applied by the server so it covers
//     every order the view matches, not the page on screen.
//   - page / limit: which page, and how many rows a page holds.
func parseOrdersView(r *http.Request) ordersView {
	q := r.URL.Query()
	v := ordersView{status: q.Get("status"), page: 1, query: q}
	v.filter.Search = strings.TrimSpace(q.Get("q"))

	limit := ordersPageSize
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
		limit = n
	}
	if n, err := strconv.Atoi(q.Get("page")); err == nil && n > 1 {
		v.page = n
	}

	v.filter.IDs = queryIDs(q, "ids", maxPickedIDs)

	switch {
	case len(v.filter.IDs) > 0:
		v.filter.NoLimit = true
	case v.status == "":
		v.filter.ActiveOnly = true
		v.filter.NoLimit = true
	default:
		if v.status != "all" {
			v.filter.Statuses = []string{v.status}
		}
		v.paged = true
		v.filter.Limit = limit
		v.filter.Offset = (v.page - 1) * limit
	}
	return v
}

// ordersPager is the board's position in its view: what it is showing of how
// many, and the links either side. Zero when there is nothing to say — a whole
// view with no search names no count.
type ordersPager struct {
	Summary string
	PrevURL string
	NextURL string
}

// listOrdersForPage is the order list behind both the page and the row
// fragment. One function so the two cannot answer the same query differently.
//
// One query for the rows, and a count only when the page could be holding
// something back: a paged view whose page came back full, or any page past the
// first. A short first page is the whole answer.
func (h *Handlers) listOrdersForPage(v ordersView) ([]*domain.Order, ordersPager, error) {
	svc := h.engine.OrderService()
	list, err := svc.ListOrdersFiltered(v.filter)
	if err != nil {
		return nil, ordersPager{}, err
	}
	var p ordersPager
	if !v.paged {
		if v.filter.Search != "" {
			p.Summary = countText(len(list)) + " matching"
		}
		return list, p, nil
	}

	total := v.filter.Offset + len(list)
	if len(list) == v.filter.Limit || v.filter.Offset > 0 {
		n, err := svc.CountOrdersFiltered(v.filter)
		if err != nil {
			// The rows still render; the pager simply does not claim a total it
			// could not read, and offers no Next it cannot justify.
			log.Printf("orders page: count for the pager: %v", err)
			return list, p, nil
		}
		total = n
	}
	if v.page > 1 {
		p.PrevURL = pageURL(v.query, v.page-1)
	}
	if v.filter.Offset+len(list) < total {
		p.NextURL = pageURL(v.query, v.page+1)
	}
	switch {
	case len(list) > 0 && (p.PrevURL != "" || p.NextURL != ""):
		p.Summary = fmt.Sprintf("%s–%s of %s", countText(v.filter.Offset+1),
			countText(v.filter.Offset+len(list)), countText(total))
	case len(list) == 0 && v.filter.Offset > 0:
		p.Summary = "past the last page — " + countText(total) + " in all"
	default:
		if v.filter.Search != "" {
			p.Summary = countText(len(list)) + " matching"
		}
	}
	return list, p, nil
}

// pageURL is the board's own URL on another page. Every other parameter rides
// along — status, search, page size — except the open modal, which belongs to
// the page it was opened on.
func pageURL(q url.Values, page int) string {
	next := url.Values{}
	for k, vs := range q {
		if k != "open" && k != "page" {
			next[k] = vs
		}
	}
	if page > 1 {
		next.Set("page", strconv.Itoa(page))
	}
	return "/orders?" + next.Encode()
}

// countText prints a count with a thousands separator: the guide's abbreviation
// rule ("The numbers themselves", rule 3) prints counts below 10,000 in full
// with one, and a table never abbreviates.
func countText(n int) string {
	s := strconv.Itoa(n)
	if n < 0 {
		return "-" + countText(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// orderStatusFilter is one status chip on the orders board.
type orderStatusFilter struct {
	Status protocol.Status
	Label  string
}

// orderStatusFilters is the board's status chips, in lifecycle order: one per
// status an order can hold. The list is the board's, so a status cannot get a
// badge in the table and no way to filter for it.
//
// Three protocol statuses have no chip because Core never writes them:
// `submitted` has no writer in shingo-core at all, and `acknowledged` has one
// caller (engine/wiring_vendor_status.go) whose arm is dead — fleet.MapState
// never yields it; both are Edge lifecycle words. `sourcing` is history only
// (migration v148 moved every live row to `queued`).
// PIN: TestOrderStatusFilters_CoverEveryStatusCoreWrites
var orderStatusFilters = []orderStatusFilter{
	{protocol.StatusPending, "Pending"},
	// The waiting rung: `queued` is the one place an order rests short of the
	// fleet, and the row says why.
	{protocol.StatusQueued, "Queued"},
	{protocol.StatusDispatched, "Dispatched"},
	{protocol.StatusInTransit, "In Transit"},
	// Staged is where a robot holds at a lane mark or a staging node — and where
	// a gate-staged parent sits for the whole of a dig it owns, because
	// staged → reshuffling is not a legal move.
	{protocol.StatusStaged, "Staged"},
	{protocol.StatusFaulted, "Faulted"},
	{protocol.StatusDelivered, "Delivered"},
	{protocol.StatusConfirmed, "Confirmed"},
	{protocol.StatusFailed, "Failed"},
	{protocol.StatusCancelled, "Cancelled"},
	{protocol.StatusSkipped, "Skipped"},
	// A compound parent that entered its dig from pending or queued
	// (dispatch.LifecycleService.BeginReshuffle).
	{protocol.StatusReshuffling, "Reshuffling"},
}

// faultLinesFor builds the rendered fault line for each faulted order on the
// page, keyed by order id, and counts the ones over the notice threshold.
//
// Only notice faults are counted: a replan is not actionable, and a chip that
// fires on every fault teaches the floor to ignore it. One history read per
// faulted order.
func (h *Handlers) faultLinesFor(orders []*domain.Order) (map[int64]template.HTML, int) {
	lines := make(map[int64]template.HTML)
	notice := 0
	cfg := h.engine.AppConfig()
	grace, noticeAfter := cfg.RDS.FaultGrace, cfg.RDS.FaultNoticeAfter
	svc := h.engine.OrderService()
	now := clock.Now().UTC()

	for _, o := range orders {
		if o.Status != protocol.StatusFaulted {
			continue
		}
		var ref protocol.TermRef
		var since, deadline time.Time
		// A read failure costs the clock, not the row: the sentence still
		// renders and simply has no duration under it.
		if hrow, err := svc.LatestOrderHistoryForStatus(o.ID, protocol.StatusFaulted); err != nil {
			log.Printf("orders page: fault row for order %d: %v", o.ID, err)
		} else if hrow != nil {
			since = hrow.CreatedAt
			deadline = since.Add(grace)
			if hrow.Ref != nil {
				ref = *hrow.Ref
			}
		}
		line := protocol.BuildFaultLine(ref, since, deadline, now, noticeAfter)
		if line.Notice {
			notice++
		}
		// Safe: FaultLine.HTML escapes every interpolated value.
		lines[o.ID] = template.HTML(line.HTML())
	}
	return lines, notice
}

// waitSinceFor answers "how long has this order been waiting" for every order on
// the page that orderIsWaiting admits, as the RFC3339 instant its current wait
// began. Keyed by order id; absent means no clock (not waiting, or its history
// row could not be read).
//
// The instant is the latest history row for the order's status, not
// orders.updated_at: updated_at means touched, and the dispatch retry loop
// touches an order that re-parks every tick. One batch read per waiting status
// on the page.
// Scar: www-wait-clock-not-updated-at
func (h *Handlers) waitSinceFor(orders []*domain.Order) map[int64]string {
	byStatus := map[protocol.Status][]int64{}
	for _, o := range orders {
		if orderIsWaiting(o) {
			byStatus[o.Status] = append(byStatus[o.Status], o.ID)
		}
	}
	if len(byStatus) == 0 {
		return nil
	}
	svc := h.engine.OrderService()
	out := make(map[int64]string)
	for status, ids := range byStatus {
		times, err := svc.LatestOrderHistoryTimesForStatus(ids, status)
		if err != nil {
			// The sentence still renders and simply has no duration under it —
			// the same trade faultLinesFor makes with the fault clock.
			log.Printf("orders page: wait clock for %d %s order(s): %v", len(ids), status, err)
			continue
		}
		for id, at := range times {
			out[id] = at.UTC().Format(time.RFC3339)
		}
	}
	return out
}

// orderIsWaiting reports whether an order is waiting now, for the page's two
// display seams (waitSinceFor, countQueueCodes): a cause on the row, and a status
// in which a cause means a present wait. That is protocol.IsWaiting's set plus
// `staged` (PopGateStaged, PopStationWait), `reshuffling` (PopCompoundParent)
// and `pending` (a dig leg parks under a cause without moving).
// PIN: TestOrderIsWaiting_IncludesStagedAndReshuffling
// PIN: TestOrderIsWaiting_ExcludesADispatchedOrderCarryingAStaleCause
// PIN: TestOrderIsWaiting_ExcludesAPendingOrderWithNoCause
// The list is local to this page: protocol.IsWaiting decides what the store
// tells a station (store/order_tell.go), so widening it there changes more.
func orderIsWaiting(o *domain.Order) bool {
	if o.QueueCause == "" {
		return false
	}
	switch o.Status {
	case protocol.StatusStaged, protocol.StatusReshuffling:
		// A robot parked at a lane's mark, or a compound parent whose chapter has
		// stopped with a leg still open.
		return true
	case protocol.StatusPending:
		// A dig leg holding where it is, under a named cause.
		return true
	default:
		return protocol.IsWaiting(o.Status)
	}
}

// countQueueCodes tallies the waiting orders by queue_code so the orders page
// can show why the set is stuck ("3 waiting for material, 2 waiting for a
// slot"), over the order list already loaded for the page.
//
// Selected on the cause, counted by the code: the cause says a wait is live
// (orderIsWaiting); the code is what queueCodeLabels renders.
// PIN: TestCountQueueCodes_SelectsOnCauseCountsByCode
func countQueueCodes(orders []*domain.Order) map[string]int {
	counts := make(map[string]int)
	for _, o := range orders {
		if !orderIsWaiting(o) {
			continue
		}
		counts[o.QueueCode]++
	}
	return counts
}

// queueCodeLabels maps each queue code to a short display label for the orders
// page summary. Every code in protocol.AllQueueCodes has one, so a new code is
// added in the formatter and here together.
// PIN: TestQueueCodeLabels_EveryQueueCodeHasAChip
func queueCodeLabels() map[string]string {
	return map[string]string{
		string(protocol.QueueWaitingForMaterial): "Waiting for material",
		string(protocol.QueueWaitingForSlot):     "Waiting for a slot",
		string(protocol.QueueStorageRearranging): "Rearranging storage",
		string(protocol.QueueWaitingForPartner):  "Waiting for partner or release",
		string(protocol.QueueFleetUnavailable):   "Robot system not responding",
		string(protocol.QueueWaitingForOutside):  "Waiting for outside material",
	}
}

func (h *Handlers) handleOrderDetail(w http.ResponseWriter, r *http.Request) {
	idStr := r.URL.Query().Get("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid order id", http.StatusBadRequest)
		return
	}

	// An order's detail is the board's modal: /orders?open=N opens it on load.
	// This redirect lands old links, bookmarks and the mission pages' "View
	// Order" links on it.
	http.Redirect(w, r, "/orders?open="+strconv.FormatInt(id, 10), http.StatusMovedPermanently)
}

func (h *Handlers) apiCancelOrder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OrderID int64 `json:"order_id"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}

	actor := h.getUsername(r)
	if err := h.orchestration.CancelOrder(req.OrderID, actor); err != nil {
		// An order that already finished (ended, or its cart set down) is a
		// refusal, not a fault: 409, with its sentence.
		status := http.StatusInternalServerError
		var finished *engine.OrderFinishedError
		if errors.As(err, &finished) {
			status = http.StatusConflict
		}
		h.jsonError(w, err.Error(), status)
		return
	}
	h.jsonSuccess(w)
}

// orderNote is one line of an order's Notes: when, and what was decided.
type orderNote struct {
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}

// auditDuplicatesHistory are the order audit actions that restate a status the
// history timeline already shows; they are left out of Notes.
var auditDuplicatesHistory = map[string]bool{
	"received": true, "cancelled": true, "failed": true, "skipped": true, "completed": true,
}

// recoveryNoteLabels name the engineer recovery verbs, whose audit rows carry an
// actor rather than a sentence.
var recoveryNoteLabels = map[string]string{
	"recovery.reapply_completion":      "Completion re-applied",
	"recovery.force_confirm_delivered": "Force-confirmed",
	"recovery.release_claim":           "Bin claim released",
	"recovery.recover_faulted":         "Recovered from fault",
	"recovery.reissue_terminate":       "Terminate re-sent",
}

// orderNotes turns an order's audit rows into its Notes, oldest first: each
// row's own sentence, or a recovery verb's label and who did it. Short by
// construction — the writers keep their sentences to one line.
func orderNotes(entries []*domain.AuditEntry) []orderNote {
	var out []orderNote
	for i := len(entries) - 1; i >= 0; i-- { // the store lists newest first
		e := entries[i]
		if auditDuplicatesHistory[e.Action] {
			continue
		}
		text := e.NewValue
		if label, ok := recoveryNoteLabels[e.Action]; ok {
			text = label
			if e.Actor != "" && e.Actor != "system" {
				text += " (by " + e.Actor + ")"
			}
		}
		if text == "" {
			text = strings.ReplaceAll(e.Action, "_", " ")
		}
		out = append(out, orderNote{At: e.CreatedAt, Text: text})
	}
	return out
}

// apiReissueTerminate re-sends the fleet terminate for an order Core ended that
// the fleet still runs — the order page's Re-send Terminate, offered when
// can_reissue_terminate. Same guards and group as /orders/cancel. Reached
// through the recovery service (it is a recovery verb), not by widening
// EngineOrchestration (TestEngineOrchestrationWidth).
func (h *Handlers) apiReissueTerminate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OrderID int64 `json:"order_id"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if err := h.engine.Recovery().ReissueTerminate(req.OrderID, h.getUsername(r)); err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonSuccess(w)
}

// apiHardReleaseOrder is the engineer's release: it asks the releaser of a
// wait Core owns to run now and answers released, or still held with the cause
// and the releaser's sentence (dispatch.StillHeldError), 200 either way: an
// answer, not a fault. A failure (no such order, a station's wait) is a 500.
// It forces nothing. It sits in the protected group beside /orders/cancel and
// /robots/force-complete, the comparable "an engineer has decided" verbs, and
// records the actor. The station HMI should never offer it: the board offers
// Release only for waits the station owns, and this door is for waits Core owns
// (canHardReleaseOrder).
// PIN: TestPinOrders_AHeldEngineersReleaseIsAnAnswer
func (h *Handlers) apiHardReleaseOrder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OrderID int64 `json:"order_id"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	actor := h.getUsername(r)
	err := h.orchestration.HardReleaseOrder(req.OrderID, actor)
	var held dispatch.StillHeldError
	switch {
	case errors.As(err, &held):
		h.jsonOK(w, struct {
			Released bool   `json:"released"`
			Cause    string `json:"cause"`
			Answer   string `json:"answer"`
		}{false, held.Cause, held.Answer})
	case err != nil:
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
	default:
		h.jsonSuccess(w)
	}
}

func (h *Handlers) apiListOrders(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	limit := 100
	if l := r.URL.Query().Get("limit"); l != "" {
		if n, err := strconv.Atoi(l); err == nil && n > 0 {
			limit = n
		}
	}
	orders, err := h.engine.OrderService().ListOrders(status, limit)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, orders)
}

func (h *Handlers) apiGetOrder(w http.ResponseWriter, r *http.Request) {
	id, ok := h.parseIDParam(w, r, "id")
	if !ok {
		return
	}
	order, err := h.engine.OrderService().GetOrder(id)
	if err != nil {
		h.jsonError(w, "not found", http.StatusNotFound)
		return
	}
	h.jsonOK(w, order)
}

func (h *Handlers) apiGetOrderEnriched(w http.ResponseWriter, r *http.Request) {
	id, ok := h.parseIDParam(w, r, "id")
	if !ok {
		return
	}
	svc := h.engine.OrderService()
	order, err := svc.GetOrder(id)
	if err != nil {
		h.jsonError(w, "not found", http.StatusNotFound)
		return
	}

	type enrichedOrder struct {
		Order        *domain.Order            `json:"order"`
		History      []*domain.OrderHistory   `json:"history,omitempty"`
		Carts        []*domain.Bin            `json:"carts,omitempty"`
		SourceNode   *domain.Node             `json:"source_node,omitempty"`
		DeliveryNode *domain.Node             `json:"delivery_node,omitempty"`
		Children     []*domain.Order          `json:"children,omitempty"`
		Parent       *domain.Order            `json:"parent,omitempty"`
		VendorDetail *fleet.VendorOrderDetail `json:"vendor_detail,omitempty"`
		Robot        *fleet.RobotStatus       `json:"robot,omitempty"`
		// RecoveredBy is the return order that takes this order's bin home
		// (store.GetOrderRecovering). The other direction needs no lookup:
		// a return order carries recovers_order_id on its own row.
		RecoveredBy *domain.Order `json:"recovered_by,omitempty"`
		// RequesterName is who asked for the order, in the row's words
		// (service.RequesterName).
		RequesterName string `json:"requester_name"`
		// CanCancel drives the manifest's Cancel Order button. Computed here
		// rather than in JS so the client-rendered controls use the same gate
		// as the server-rendered list rows.
		CanCancel bool `json:"can_cancel"`
		// CanHardRelease drives the Release If Clear button, computed here for the
		// same reason: true only for a staged wait Core owns
		// (canHardReleaseOrder); a station-owned wait belongs to its board.
		CanHardRelease bool `json:"can_hard_release"`
		// CanReissueTerminate drives Re-send Terminate: Core ended the order and
		// the fleet, asked live just now, still reports it running — a terminate
		// it did not take (engine.chaseUnterminatedOrders re-sends on its own).
		CanReissueTerminate bool `json:"can_reissue_terminate"`
		// Notes are the order's audit rows that record a decision its history
		// does not (a half-swap, a re-sent terminate, the fleet going quiet
		// about it), one short line each (orderNotes), and each move of its bins
		// by a person at a robot's controls, in its record's own words.
		Notes []orderNote `json:"notes,omitempty"`
		// FaultLine is the rendered fault sentence with its live-clock spans,
		// for a faulted order. Server-rendered for the same reason CanCancel is
		// computed here: the threshold is Core's, and the modal must say what
		// the board says. Every value inside is escaped by FaultLine.HTML.
		FaultLine string `json:"fault_line,omitempty"`
		// Route is the order's route, domain.RouteStops, and RouteView its
		// strip: computed here, as the board's partial computes them, so the
		// pop-up's hero and timeline draw the one rule and have none of their
		// own (TestOrderRouteRuleMatchesThePopup).
		Route     []domain.RouteStop `json:"route"`
		RouteView domain.RouteView   `json:"route_view"`
	}

	// A wait that ended is not shown as one: the store clears queue_reason on a
	// move out of a waiting status (waitEndsSQL), and this covers a row whose
	// reason outlived its wait. Same predicate as the page's counts.
	// Scar: www-modal-ended-wait-reason
	if !orderIsWaiting(order) {
		order.QueueReason = ""
	}

	result := enrichedOrder{
		Order:          order,
		CanCancel:      canCancelStatus(order.Status),
		CanHardRelease: canHardReleaseOrder(order),
		RequesterName:  service.RequesterName(order.RecoversOrderID, order.Requester(), h.engine.NodeService().StationName),
	}

	result.History, _ = svc.ListOrderHistory(id)
	if entries, err := h.engine.AuditService().ListForEntity("order", id); err == nil {
		result.Notes = orderNotes(entries)
	}
	if moves, err := h.engine.Reconciliation().OrderHandMoves(id); err == nil {
		for _, m := range moves {
			result.Notes = append(result.Notes, orderNote{At: m.CreatedAt, Text: m.Detail})
		}
		slices.SortStableFunc(result.Notes, func(a, b orderNote) int { return a.At.Compare(b.At) })
	}

	if order.Status == protocol.StatusFaulted {
		if lines, _ := h.faultLinesFor([]*domain.Order{order}); lines != nil {
			result.FaultLine = string(lines[order.ID])
		}
	}

	if len(order.Carts) > 0 {
		// The carts alone (their rows), in the order they are lifted.
		result.Carts, _ = h.engine.BinService().CartsOfOrder(order.ID)
	}
	if order.SourceNode != "" {
		result.SourceNode, _ = h.engine.NodeService().GetByName(order.SourceNode)
	}
	if order.DeliveryNode != "" {
		result.DeliveryNode, _ = h.engine.NodeService().GetByName(order.DeliveryNode)
	}
	if order.ParentOrderID != nil {
		result.Parent, _ = svc.GetOrder(*order.ParentOrderID)
	}

	if order.Status == protocol.StatusCancelled {
		result.RecoveredBy, _ = svc.GetOrderRecovering(id)
	}

	children, _ := svc.ListChildOrders(id)
	if len(children) > 0 {
		result.Children = children
	}

	if order.VendorOrderID != "" {
		if vc, ok := h.engine.Fleet().(fleet.VendorCommander); ok {
			result.VendorDetail, _ = vc.GetVendorOrderDetail(order.VendorOrderID)
		}
	}
	result.CanReissueTerminate = (order.Status == protocol.StatusCancelled || order.Status == protocol.StatusFailed) &&
		result.VendorDetail != nil && !result.VendorDetail.IsTerminal
	// A finished order has no live robot. The robot's status is where it is
	// NOW: on an order that finished hours ago it described the robot's next
	// job, under this order's name.
	if order.RobotID != "" && !protocol.IsTerminal(order.Status) {
		if rs, ok := h.engine.GetCachedRobotStatus(order.RobotID); ok {
			result.Robot = &rs
		}
	}
	result.Route = domain.RouteStops(order)
	result.RouteView = domain.RouteViewOf(result.Route, order.Status)

	h.jsonOK(w, result)
}

func (h *Handlers) apiSetOrderPriority(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OrderID  int64 `json:"order_id"`
		Priority int   `json:"priority"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}

	if _, err := h.engine.OrderService().SetPriority(req.OrderID, req.Priority); err != nil {
		if err.Error() == "order not found" {
			h.jsonError(w, err.Error(), http.StatusNotFound)
			return
		}
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonSuccess(w)
}

func (h *Handlers) apiManualOrderSubmit(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OrderType    string `json:"order_type"`
		SourceNode   string `json:"source_node"`
		DeliveryNode string `json:"delivery_node"`
		StagingNode  string `json:"staging_node"`
		Priority     int    `json:"priority"`
		Description  string `json:"description"`
		PayloadCode  string `json:"payload_code"`
		BinLabel     string `json:"bin_label"`
		Quantity     int    `json:"quantity"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}

	if req.OrderType == "" {
		h.jsonError(w, "order_type is required", http.StatusBadRequest)
		return
	}
	if req.Quantity <= 0 {
		req.Quantity = 1
	}

	orderUUID := uuid.New().String()
	src := protocol.Address{Role: protocol.RoleCore, Station: domain.RequesterOperator}
	dst := protocol.Address{Role: protocol.RoleCore}

	// Every spot order this handler files is no_demand, stamped at its create
	// site: intake classifies a protocol request from its envelope, and an
	// unstamped one lands orphan. The bin-move door stamps its own
	// (engine.CreateBinMove). Stamped here, not inferred from the requester
	// downstream: the class is known at the create site.

	switch req.OrderType {
	case "staged":
		h.submitSpotComplexOrder(w, req.SourceNode, req.StagingNode, req.DeliveryNode,
			req.PayloadCode, req.Description, req.Priority, orderUUID, src, dst)
		return
	case "retrieve_specific":
		h.submitSpotRetrieveSpecific(w, req.BinLabel, req.DeliveryNode, req.Description, req.Priority, orderUUID)
		return
	}

	// Transport types: move, retrieve, retrieve_empty, passed through as typed
	// (the RetrieveEmpty bool form is normalized in dispatch/lifecycle_service.go
	// for Edge callers).
	orderType := protocol.OrderType(req.OrderType)

	// Batch retrieve: create N independent orders
	if req.Quantity > 20 {
		req.Quantity = 20
	}
	if req.Quantity > 1 && (orderType == protocol.OrderTypeRetrieve || orderType == protocol.OrderTypeRetrieveEmpty) {
		var firstOrderID int64
		var firstStatus string
		created := 0
		for i := 1; i <= req.Quantity; i++ {
			batchUUID := fmt.Sprintf("%s-%d", orderUUID, i)
			orderReq := &protocol.OrderRequest{
				OrderUUID:    batchUUID,
				OrderType:    orderType,
				PayloadCode:  req.PayloadCode,
				PayloadDesc:  req.Description,
				Quantity:     1,
				SourceNode:   req.SourceNode,
				DeliveryNode: req.DeliveryNode,
				Priority:     req.Priority,
				OriginClass:  protocol.OriginClassNoDemand,
			}
			env, err := protocol.NewEnvelope(protocol.TypeOrderRequest, src, dst, orderReq)
			if err != nil {
				log.Printf("spot batch order %d/%d envelope error: %v", i, req.Quantity, err)
				continue
			}
			h.engine.Dispatcher().HandleOrderRequest(env, orderReq)
			// Read every one back: `count` is the orders that exist and are
			// not terminal, not the number asked for.
			// Scar: www-manual-batch-count
			o, err := h.engine.OrderService().GetOrderByUUID(batchUUID)
			if err != nil || protocol.IsTerminal(o.Status) {
				continue
			}
			created++
			if firstOrderID == 0 {
				firstOrderID = o.ID
				firstStatus = string(o.Status)
			}
		}
		if created == 0 {
			h.jsonError(w, fmt.Sprintf("order creation failed: none of the %d orders could be created", req.Quantity), http.StatusInternalServerError)
			return
		}
		h.jsonOK(w, map[string]any{
			"order_id": firstOrderID,
			"status":   firstStatus,
			"count":    created,
		})
		return
	}

	orderReq := &protocol.OrderRequest{
		OrderUUID:    orderUUID,
		OrderType:    orderType,
		PayloadCode:  req.PayloadCode,
		PayloadDesc:  req.Description,
		Quantity:     1,
		SourceNode:   req.SourceNode,
		DeliveryNode: req.DeliveryNode,
		Priority:     req.Priority,
		OriginClass:  protocol.OriginClassNoDemand,
	}

	env, err := protocol.NewEnvelope(protocol.TypeOrderRequest, src, dst, orderReq)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	h.engine.Dispatcher().HandleOrderRequest(env, orderReq)
	h.readBackManualOrder(w, orderUUID)
}

func (h *Handlers) submitSpotComplexOrder(w http.ResponseWriter,
	sourceNode, stagingNode, deliveryNode, payloadCode, desc string,
	priority int, orderUUID string, src, dst protocol.Address) {

	if sourceNode == "" {
		h.jsonError(w, "source node is required for staged orders", http.StatusBadRequest)
		return
	}
	if stagingNode == "" {
		h.jsonError(w, "staging node is required for staged orders", http.StatusBadRequest)
		return
	}
	if deliveryNode == "" {
		h.jsonError(w, "delivery node is required for staged orders", http.StatusBadRequest)
		return
	}

	payloadCode = h.payloadAtSource(sourceNode, payloadCode)

	complexReq := &protocol.ComplexOrderRequest{
		OrderUUID:   orderUUID,
		PayloadCode: payloadCode,
		PayloadDesc: desc,
		Quantity:    1,
		Priority:    priority,
		OriginClass: protocol.OriginClassNoDemand,
		Steps: []protocol.ComplexOrderStep{
			{Action: "pickup", Node: sourceNode, Takes: protocol.TakesNew},
			// Declared exclusive: Core's role test cannot recognise a staging
			// node, so undeclared it is reserved and checked by nothing. Here the
			// request names it (staging_node, required above).
			// PIN: TestStagedOrder_DeclaresTheStagingDropoffExclusive
			{Action: "dropoff", Node: stagingNode, ExclusiveSlot: true},
			{Action: "wait"},
			{Action: "pickup", Node: stagingNode, Takes: protocol.TakesOwn},
			// Not declared: the delivery node is routinely a line node, and
			// gating a line dropoff deadlocks. Same PIN.
			{Action: "dropoff", Node: deliveryNode},
		},
	}

	env, err := protocol.NewEnvelope(protocol.TypeComplexOrderRequest, src, dst, complexReq)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	h.engine.Dispatcher().HandleComplexOrderRequest(env, complexReq)
	h.readBackManualOrder(w, orderUUID)
}

// payloadAtSource answers what is in the bin a staged order is about to pick
// up: the one bin at a concrete source node. Dispatch reads the order's payload
// to pick the robot group and load sequence (Dispatcher.robotGroupForPayload,
// Dispatcher.loadSequenceForPayload), so the bin's answer beats the operator's.
// PIN: TestStagedOrder_TakesThePayloadFromTheBinNotTheOperator
//
// A group source keeps the operator's answer: there the payload is the selector
// that chooses among the group's children (plan.Planner.StepNode). No such node,
// a lookup error, or other than one bin there returns what the caller sent. The
// name resolves as intake resolves it (GetNodeByDotName).
func (h *Handlers) payloadAtSource(sourceNode, asked string) string {
	node, err := h.engine.NodeService().GetByDotName(sourceNode)
	if err != nil || node == nil || node.IsSynthetic {
		return asked
	}
	binsThere, err := h.engine.NodeService().ListBinsByNode(node.ID)
	if err != nil || len(binsThere) != 1 {
		return asked
	}
	found := binsThere[0].PayloadCode
	// Not silent: the screen no longer offers the field, but an API client
	// still can, and being overruled without a word is how a caller ends up
	// debugging the wrong thing.
	if asked != "" && asked != found {
		log.Printf("staged order at %s: bin %s holds %q, request asked for %q — using the bin's",
			sourceNode, binsThere[0].Label, found, asked)
	}
	return found
}

// readBackManualOrder answers a submission: a 2xx means an order exists and is
// on its way; a row intake already ended is an error response, not a success
// carrying bad news.
// Scar: www-manual-order-read-back
func (h *Handlers) readBackManualOrder(w http.ResponseWriter, orderUUID string) {
	order, err := h.engine.OrderService().GetOrderByUUID(orderUUID)
	if err != nil {
		h.jsonError(w, "order creation failed: it was submitted but could not be read back ("+err.Error()+")", http.StatusInternalServerError)
		return
	}
	// Intake can reject synchronously: the planner refuses and fails the row
	// before this line runs. The order exists, but nothing is carrying it.
	if protocol.IsTerminal(order.Status) {
		detail := order.ErrorDetail
		if detail == "" {
			detail = "the order was " + string(order.Status) + " as soon as it was submitted"
		}
		h.jsonError(w, "order creation failed: "+detail, http.StatusInternalServerError)
		return
	}

	h.jsonOK(w, map[string]any{
		"order_id": order.ID,
		"status":   order.Status,
	})
}

// submitSpotRetrieveSpecific is the operator's half of the one bin-move door:
// name a bin, and wherever it is now is the source. Everything below the
// request shape is shared with the bins page (fileBinMove).
func (h *Handlers) submitSpotRetrieveSpecific(w http.ResponseWriter, binLabel, deliveryNode, desc string, priority int, orderUUID string) {
	h.fileBinMove(w, engine.BinMoveRequest{
		Selection:    engine.BinSelectionByLabel,
		BinLabel:     binLabel,
		DestNodeName: deliveryNode,
		RequestedBy:  domain.RequesterOperator,
		EdgeUUID:     orderUUID,
		Priority:     priority,
		Desc:         desc,
	})
}

// fileBinMove files one named bin's move through the one bin-move door
// (CreateBinMove) and answers with the order as acquiring left it. It is the
// tail every person's bin-move button shares — the Orders page's "Retrieve
// Specific Bin" and the bins page's "Request move" — so each refuses what the
// door refuses, with the door's sentence and status, and none keeps a private
// answer of its own.
func (h *Handlers) fileBinMove(w http.ResponseWriter, req engine.BinMoveRequest) {
	result, err := h.orchestration.CreateBinMove(req)
	if err != nil {
		h.jsonError(w, err.Error(), binMoveStatus(err))
		return
	}
	// A lane that would not take the move yet is not a refusal — the order is
	// real and the scanner drives it in when the lane clears. Reporting it as
	// `dispatched` would tell the operator a robot is coming that is not; the
	// status and the reason together are what the screen renders.
	if result.Queued {
		h.jsonOK(w, map[string]any{
			"order_id":     result.OrderID,
			"status":       protocol.StatusQueued,
			"queue_reason": result.QueueReason,
			"to":           result.ToNode,
		})
		return
	}
	h.jsonOK(w, map[string]any{
		"order_id": result.OrderID,
		"status":   protocol.StatusDispatched,
		"to":       result.ToNode,
	})
}

func (h *Handlers) apiListAvailableBins(w http.ResponseWriter, r *http.Request) {
	bins, err := h.engine.BinService().ListBins()
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	type availableBin struct {
		Label       string `json:"label"`
		NodeName    string `json:"node_name"`
		Zone        string `json:"zone"`
		PayloadCode string `json:"payload_code"`
	}

	// Build a map of node_id -> zone for quick lookup
	nodes, _ := h.engine.NodeService().ListNodes()
	nodeZone := make(map[int64]string, len(nodes))
	for _, n := range nodes {
		nodeZone[n.ID] = n.Zone
	}

	var result []availableBin
	for _, b := range bins {
		if b.ClaimedBy != nil || b.NodeID == nil {
			continue
		}
		zone := nodeZone[*b.NodeID]
		result = append(result, availableBin{
			Label:       b.Label,
			NodeName:    b.NodeName,
			Zone:        zone,
			PayloadCode: b.PayloadCode,
		})
	}

	h.jsonOK(w, result)
}
