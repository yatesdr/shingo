//go:build docker

package www

import (
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

// renderOrdersPage runs the real handler — the page's data is assembled there,
// so a test that rendered the template with a hand-built map would be asserting
// its own fixture. The template set is loaded exactly as router.go loads it.
func renderOrdersPage(t *testing.T, h *Handlers, query string) string {
	t.Helper()
	if len(h.tmpls) == 0 {
		base := template.New("").Funcs(templateFuncs(h.engine.NodeService()))
		base = template.Must(base.ParseFS(templateFS, "templates/layout.html", "templates/partials/*.html"))
		pages, err := fs.Glob(templateFS, "templates/*.html")
		testutil.MustNoErr(t, err, "glob templates")
		for _, p := range pages {
			name := p[len("templates/"):]
			if name == "layout.html" {
				continue
			}
			clone := template.Must(base.Clone())
			h.tmpls[name] = template.Must(clone.ParseFS(templateFS, p))
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/orders"+query, nil)
	rec := httptest.NewRecorder()
	h.handleOrders(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("orders page status = %d, want 200", rec.Code)
	}
	return rec.Body.String()
}

// parkOrder seeds an order resting in an acquiring status under a cause, the way
// a real park leaves it: the live columns written through the one writer, so the
// history row for the episode gets its code too.
func parkOrder(t *testing.T, db *store.DB, uuid string, status protocol.Status, code protocol.QueueCode, reason string) *orders.Order {
	t.Helper()
	o := &orders.Order{
		EdgeUUID: uuid, StationUID: "line-1", OrderType: protocol.OrderTypeRetrieve,
		Status: status, Quantity: 1, DeliveryNode: "LINE1-IN", PayloadCode: "PART-A",
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create "+uuid)
	testutil.MustNoErr(t, db.SetOrderQueueDetail(o.ID, reason, code, "test-cause"), "park "+uuid)
	return o
}

// TestOrdersPage_ASourcingOrderSaysWhyItIsWaiting pins the board's rendering of
// a wait: operators see what is being sourced and why. Two queued orders under
// different causes each print their own wait sentence, and the summary that
// counts the waits does not name itself after one rung of the set.
func TestOrdersPage_ASourcingOrderSaysWhyItIsWaiting(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)

	parkOrder(t, db, "sv-queued", protocol.StatusQueued,
		protocol.QueueStorageRearranging, "Storage is being rearranged at ALN_001")
	parkOrder(t, db, "sv-material", protocol.StatusQueued,
		protocol.QueueWaitingForMaterial, "Waiting for material: PART-A")

	body := renderOrdersPage(t, h, "?status=all")

	if !strings.Contains(body, "Storage is being rearranged at ALN_001") {
		t.Error("the queued order's wait sentence is not on the page at all")
	}
	if !strings.Contains(body, "Waiting for material: PART-A") {
		t.Error("an order waiting for material has no wait sentence on the page, and the operator " +
			"has no way to see what is being sourced or why")
	}

	// The summary chips count every order that is WAITING (countQueueCodes keys on
	// orderIsWaiting — a live cause, in a status where a cause means a present
	// wait), so a label naming one rung of that set describes the wrong number.
	if strings.Contains(body, "Why queued:") {
		t.Error("the wait summary calls itself \"Why queued\" while counting staged and reshuffling " +
			"waits too — the label names one rung of the set it is a summary of")
	}
}

// TestOrdersPage_AWaitCarriesItsOwnClock pins the third part of a wait's line
// (status word, wait sentence, how long): a parked order renders a live
// duration span (data-since, read by shared/clock.js). It does not yet tell the
// history row from orders.updated_at (docs/scars.md, www-wait-clock-not-updated-at).
func TestOrdersPage_AWaitCarriesItsOwnClock(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)

	o := parkOrder(t, db, "sv-clock", protocol.StatusQueued,
		protocol.QueueWaitingForMaterial, "Waiting for material: PART-A")
	// Resting in this episode for twenty minutes.
	_, err := db.DB.Exec(
		`UPDATE order_history SET created_at = NOW() - INTERVAL '20 minutes' WHERE order_id=$1`, o.ID)
	testutil.MustNoErr(t, err, "backdate the episode")

	body := renderOrdersPage(t, h, "?status=all")

	if !strings.Contains(body, "orders-wait-since") {
		t.Fatalf("the parked order carries no wait clock. A wait sentence with no duration beside it "+
			"cannot tell an operator whether the plant is busy or wedged.\nPage:\n%s", body)
	}
	if !strings.Contains(body, "data-since=") {
		t.Error("the clock is not a live duration span — data-since is the contract " +
			"shared/clock.js installLiveDurations reads, and every other clock on this page uses it")
	}
}

// TestOrdersPage_ADispatchedOrderCarriesNoWaitClock is the selectivity half:
// an order the fleet is carrying is not waiting, and a ticking duration on it
// would read as a stall.
func TestOrdersPage_ADispatchedOrderCarriesNoWaitClock(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)

	o := parkOrder(t, db, "sv-moving", protocol.StatusQueued,
		protocol.QueueWaitingForMaterial, "Waiting for material: PART-A")
	// The fleet's yes is the one write of `dispatched`: Core asks for the job
	// from queued, and the yes names it and ends the wait in one statement.
	testdb.SeedAsk(t, db, o.ID, protocol.StatusQueued, "sg-sv-moving")
	_, moved, err := db.FleetYes(o.ID, protocol.StatusQueued, "sg-sv-moving", "", "", nil, "on its way",
		store.HistoryReason{}, protocol.OrderUpdate{})
	testutil.MustNoErr(t, err, "queued→dispatched")
	if !moved {
		t.Fatal("queued→dispatched refused")
	}

	body := renderOrdersPage(t, h, "?status=all")
	if strings.Contains(body, "orders-wait-since") {
		t.Errorf("a dispatched order carries a wait clock. The clock is for an order that is "+
			"waiting; on one the fleet is already carrying it reads as a stall.\nPage:\n%s", body)
	}
}

// TestOrdersPage_ATruncatedBoardSaysSo pins the pager's count in both
// directions: "1–3 of 5" when the page holds orders back, and no "of N" when it
// holds everything the filter matches (a notice that is always on is one nobody
// reads).
//
// Scar: `status=all` is paged, and it once truncated in silence: the oldest
// orders were simply not on the board, with no control and no count to say they
// existed.
func TestOrdersPage_ATruncatedBoardSaysSo(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)

	for i := range 5 {
		parkOrder(t, db, fmt.Sprintf("trunc-%d", i), protocol.StatusQueued,
			protocol.QueueWaitingForMaterial, "Waiting for material: PART-A")
	}

	// Held back: five exist, the page is asked for three.
	body := renderOrdersPage(t, h, "?status=all&limit=3")
	if !strings.Contains(body, "1–3 of 5") {
		t.Errorf("a board showing 3 of 5 orders says nothing about the other 2.\n" +
			"An operator looking for an order that IS there reads an empty answer as the truth.")
	}

	// Complete: the page holds everything the filter matches.
	body = renderOrdersPage(t, h, "?status=all&limit=50")
	if strings.Contains(body, " of 5") {
		t.Errorf("the board claims to be truncated while showing every order the filter matches — " +
			"a notice that is always on is one nobody reads.")
	}
}
