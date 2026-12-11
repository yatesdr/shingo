package service

import (
	"reflect"
	"testing"

	"shingo/protocol/testutil"
)

// routingSetQueryBudget is GET /api/processes/{id}/routing-nodes, the Routing
// tab's read, opened and re-opened while an engineer works through a plant's
// names on the Edge's one connection: the process row (the 404), the routing
// rows, and the process's live claims (each row's StyleCount).
const routingSetQueryBudget = 3

func TestRoutingSet_QueryCount(t *testing.T) {
	t.Parallel()
	fx := seedBudgetFixture(t)
	svc := NewProcessService(fx.db)

	fx.counter.Reset()
	rows, err := svc.RoutingSet(fx.processID)
	testutil.MustNoErr(t, err, "RoutingSet")
	got := fx.counter.Count()

	if len(rows) == 0 {
		t.Fatal("the fixture's routing set is empty — this budget would pass vacuously")
	}
	// The budget is not met by dropping the claims read, which fills
	// StyleCount: the one-pass answer must equal the two-pass one (every
	// count here is zero, so "some row has a count" would be vacuous).
	want, err := fx.db.ListRoutingNodesWithCounts(fx.processID)
	testutil.MustNoErr(t, err, "ListRoutingNodesWithCounts")
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("the one-pass read returned different rows from ListRoutingNodesWithCounts.\n"+
			" one pass: %+v\n two pass: %+v", rows, want)
	}
	if got > routingSetQueryBudget {
		t.Errorf("the routing-nodes route issued %d queries for %d rows; the budget is %d.\n"+
			"  A query that feeds nothing into the response is a query on the one SQLite "+
			"connection the whole Edge shares.",
			got, len(rows), routingSetQueryBudget)
	}
	t.Logf("routing-nodes: %d queries, %d rows", got, len(rows))
}
