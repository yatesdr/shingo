package www

import (
	"html/template"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store"
)

// A cancelled order with a bin-return notice prints the one line; an order
// without one prints nothing extra, and a page built without the map renders.
func TestEdgeOrders_CancelledOrderShowsItsBinReturnLine(t *testing.T) {
	t.Parallel()
	orders := []domain.Order{
		{ID: 3, UUID: "edge-cancelled-3", OrderType: protocol.OrderTypeRetrieve, Status: protocol.StatusCancelled},
		{ID: 4, UUID: "edge-cancelled-4", OrderType: protocol.OrderTypeRetrieve, Status: protocol.StatusCancelled},
	}
	html := renderOrdersBody(t, map[string]any{
		"ActiveOrders": orders,
		"BinReturns":   map[int64][]string{3: {"Bin B7 returning to SMN_001"}},
	})
	if strings.Count(html, "Bin B7 returning to SMN_001") != 1 {
		t.Errorf("the bin-return line is not rendered exactly once:\n%s", html)
	}

	html = renderOrdersBody(t, map[string]any{"ActiveOrders": orders})
	if strings.Contains(html, "returning to") {
		t.Errorf("a line rendered with no notice:\n%s", html)
	}
}

// TestEdgeOrders_AnOrderThatLeftTwoBinsShowsALinePerBin: Core sends a notice
// per bin, keyed by the order's uuid, and an order that left two bins (one on
// the robot's deck, one set down short of its drop) gets one for each. The
// Orders page prints a line for each bin at its own state: the second bin's
// returning is not refused because the first bin is already returned.
func TestEdgeOrders_AnOrderThatLeftTwoBinsShowsALinePerBin(t *testing.T) {
	t.Parallel()
	h, _ := newTestHandlers(t)
	h.tmpl = template.Must(template.New("").Funcs(templateFuncs()).
		ParseFS(templatesFS, "templates/*.html", "templates/partials/*.html"))
	db := dbOf(h)
	id, err := db.CreateOrder("edge-two-bins", protocol.OrderTypeComplex, nil, false, 1, "SYN-LINE-1", "", "",
		protocol.Height{}, false, "SYN-PART", "", "")
	testutil.MustNoErr(t, err, "the order")
	testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(protocol.StatusCancelled)), "cancel it")
	for _, r := range []store.BinReturn{
		{OrderUUID: "edge-two-bins", BinLabel: "SYN-B1", State: protocol.BinReturnReturned, Destination: "SYN-SMN-1"},
		{OrderUUID: "edge-two-bins", BinLabel: "SYN-B2", State: protocol.BinReturnReturning, Destination: "SYN-SMN-2"},
	} {
		_, err := db.UpsertBinReturn(r)
		testutil.MustNoErr(t, err, "notice for "+r.BinLabel)
	}

	rec := httptest.NewRecorder()
	h.handleOrdersPartial(rec, httptest.NewRequest(http.MethodGet, "/orders/partial?status=all", nil))
	html := rec.Body.String()
	for _, want := range []string{"Bin SYN-B1 returned to SYN-SMN-1", "Bin SYN-B2 returning to SYN-SMN-2"} {
		if n := strings.Count(html, want); n != 1 {
			t.Errorf("%q is on the page %d times, want once:\n%s", want, n, html)
		}
	}
}

// An ended order prints why it ended — Core's reason, one line — and an order
// with none prints nothing extra; a page built without the map renders.
func TestEdgeOrders_AnEndedOrderShowsWhyItEnded(t *testing.T) {
	t.Parallel()
	const why = "fleet order stopped — RDS error 60009: Cannot find path to new block target [PLN_05]"
	orders := []domain.Order{
		{ID: 5, UUID: "edge-cancelled-5", OrderType: protocol.OrderTypeComplex, Status: protocol.StatusCancelled},
		{ID: 6, UUID: "edge-cancelled-6", OrderType: protocol.OrderTypeComplex, Status: protocol.StatusCancelled},
	}
	html := renderOrdersBody(t, map[string]any{
		"ActiveOrders": orders,
		"EndReasons":   map[int64]string{5: why},
	})
	if strings.Count(html, "RDS error 60009") != 1 {
		t.Errorf("the end reason is not rendered exactly once:\n%s", html)
	}
	html = renderOrdersBody(t, map[string]any{"ActiveOrders": orders})
	if strings.Contains(html, "RDS error") {
		t.Errorf("a reason rendered with no map:\n%s", html)
	}
}
