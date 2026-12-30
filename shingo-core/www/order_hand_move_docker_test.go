//go:build docker

package www

import (
	"encoding/json"
	"html/template"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// TestOrderDetail_SaysItsBinWasMovedByHand: an order's page says each move of its
// bins by a person at a robot's controls among its notes, and of no other
// order's; a bin such a move left lost shows on the bins page with its note, not
// as a bin on its way, while its order is live.
func TestOrderDetail_SaysItsBinWasMovedByHand(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	sd := testdb.SetupStandardData(t, db)
	from, to := &nodes.Node{Name: "HM-FROM", Enabled: true}, &nodes.Node{Name: "HM-TO", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(from), "the spot lifted from")
	testutil.MustNoErr(t, db.CreateNode(to), "the spot set down on")
	order := func(uuid string) *orders.Order {
		return testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.EdgeUUID, o.StationUID, o.Status = uuid, "edge.hm", protocol.StatusInTransit
			o.SourceNode, o.DeliveryNode = "HM-FROM", "HM-LINE"
		})
	}
	moved, other := order("hm-moved"), order("hm-other")
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, from.ID, "HM-BIN")
	testdb.ClaimBinForTest(t, db, bin.ID, moved.ID)
	testutil.MustNoErr(t, db.AppendAudit("order", moved.ID, "fleet_still_running", "", "the fleet went quiet", "system"), "an earlier note")
	setDown := func(from, to int64, want service.SetDownResult) {
		t.Helper()
		got, err := h.engine.BinService().SetDownByHand(service.HandSetDown{BinID: bin.ID, From: from, To: to, Holder: moved.ID,
			Moved: "bin HM-BIN was moved by hand to HM-TO", Lost: "bin HM-BIN was set down at no known spot", Note: "set down by hand at no known spot"})
		if err != nil || got != want {
			t.Fatalf("set down = %v, %v, want %v", got, err, want)
		}
	}
	setDown(from.ID, to.ID, service.SetDownBooked)
	setDown(to.ID, 0, service.SetDownLost)

	notes := func(o *orders.Order) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.apiGetOrderEnriched(rec, httptest.NewRequest(http.MethodGet, "/api/orders/enriched?id="+strconv.FormatInt(o.ID, 10), nil))
		var got struct {
			Notes []orderNote `json:"notes"`
		}
		testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &got), "the order's detail")
		var texts []string
		for _, n := range got.Notes {
			texts = append(texts, n.Text)
		}
		return strings.Join(texts, "; ")
	}
	if got, want := notes(moved), "the fleet went quiet; bin HM-BIN was moved by hand to HM-TO; "+
		"bin HM-BIN was set down at no known spot"; got != want {
		t.Errorf("notes %q, want %q", got, want)
	}
	if got := notes(other); got != "" {
		t.Errorf("the other order's notes %q, want none", got)
	}

	page := template.Must(template.New("").Funcs(templateFuncs(h.engine.NodeService())).
		ParseFS(templateFS, "templates/layout.html", "templates/partials/*.html"))
	h.tmpls["bins.html"] = template.Must(page.ParseFS(templateFS, "templates/bins.html"))
	rec := httptest.NewRecorder()
	h.handleBins(rec, httptest.NewRequest(http.MethodGet, "/bins", nil))
	if body := rec.Body.String(); !strings.Contains(body, "stranded &mdash; set down by hand at no known spot") {
		t.Errorf("the bins page (status %d) does not show the lost bin's note", rec.Code)
	}
}
