//go:build docker

package engine

import (
	"strconv"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// chaseFleet is the fleet as the chase asks it: one live state per vendor order.
type chaseFleet struct{ state map[string]string }

func (f *chaseFleet) GetVendorOrderDetail(id string) (*fleet.VendorOrderDetail, error) {
	s := f.state[id]
	return &fleet.VendorOrderDetail{State: s, IsTerminal: s == "STOPPED" || s == "FINISHED"}, nil
}

func (f *chaseFleet) ExecuteVendorCommand(fleet.VendorCommand) (*fleet.VendorCommandResult, error) {
	return nil, nil
}

// TestTerminateChase pins the noticing of an order shingo ended that the fleet
// still runs (a terminate it refused): three re-sends on the order's audit
// trail, then one row saying a person has to stop it, then nothing more — and
// once the fleet ends it, the row's fleet state is recorded so it drops out.
//
// MUTATION: make chaseUnterminatedOrders skip the CancelOrder call, or drop the
// d.IsTerminal arm, and the counts / the final vendor_state assertion fail.
func TestTerminateChase(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())

	o := &orders.Order{
		EdgeUUID: "chase-1", StationUID: "line-1", OrderType: "retrieve",
		Status: protocol.StatusInTransit, Quantity: 1, PayloadCode: sd.Payload.Code,
		DeliveryNode: sd.LineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create order")
	testutil.MustNoErr(t, db.UpdateOrderVendor(o.ID, "sg-chase-1", "RUNNING", "AMR-06"), "vendor state")
	testdb.SeedOrderStatus(t, db, o.ID, string(protocol.StatusCancelled), "cancelled by admin")
	// Ended a minute ago: past the settle, inside the window.
	if _, err := db.DB.Exec(`UPDATE orders SET updated_at = $1 WHERE id = $2`, time.Now().UTC().Add(-time.Minute), o.ID); err != nil {
		t.Fatalf("age the row: %v", err)
	}

	fl := &chaseFleet{state: map[string]string{"sg-chase-1": "RUNNING"}}
	attempts := map[int64]int{}
	rowsOf := func(action string) []string {
		rows, err := db.ListEntityAudit("order", o.ID)
		testutil.MustNoErr(t, err, "list audit")
		var out []string
		for _, r := range rows {
			if r.Action == action {
				out = append(out, r.NewValue)
			}
		}
		return out
	}
	count := func(action string) int { return len(rowsOf(action)) }

	for i := 0; i < 5; i++ {
		eng.chaseUnterminatedOrders(fl, attempts)
	}
	if got := count("fleet_terminate_resent"); got != terminateChaseAttempts {
		t.Errorf("re-sends = %d, want %d — bounded, not every pass forever", got, terminateChaseAttempts)
	}
	// The terminate was really sent: the simulator holds no such order and
	// refuses it, and the refusal is on the row beside the count. (Audit rows
	// list newest first, so the first send is the last row.)
	if sent := rowsOf("fleet_terminate_resent"); len(sent) == 0 ||
		sent[len(sent)-1] != "RDS still RUNNING (AMR-06); terminate re-sent 1/3: simulator: order sg-chase-1 not found" {
		t.Errorf("first re-send row = %q, want the count and the fleet's refusal", sent)
	}
	if got := count("fleet_still_running"); got != 1 {
		t.Errorf("still-running alerts = %d, want exactly 1", got)
	}

	fl.state["sg-chase-1"] = "STOPPED"
	eng.chaseUnterminatedOrders(fl, attempts)
	got, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload")
	if got.VendorState != "STOPPED" {
		t.Errorf("vendor_state = %q, want STOPPED once the fleet ended it (the row drops out)", got.VendorState)
	}
	if len(attempts) != 0 {
		t.Errorf("attempts kept for an order the fleet ended: %v", attempts)
	}
}

// TestTerminateChase_TheRowsItChasesAndTheJobsItStops: a pass picks a row
// (ListEndedWithLiveVendorState) only when the order is cancelled or failed,
// names a job whose recorded fleet state is not blank, FINISHED or STOPPED,
// and was last written between two hours and thirty seconds ago. It stops
// that row's own job, three times, then alerts once, then nothing; a row the
// fleet reports ended drops out. A live carried-bin recovery on the same
// robot is never picked and its job never stopped. The in-process simulator
// is no fleet.VendorCommander, so the chase loop never runs against it.
func TestTerminateChase_TheRowsItChasesAndTheJobsItStops(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	backend := testdb.NewTrackingBackend()
	eng := newTestEngine(t, db, backend)
	now := time.Now().UTC()
	fl := &chaseFleet{state: map[string]string{}}

	type row struct {
		name     string
		status   protocol.Status
		job      string // vendor order id, "" for none
		state    string // the row's recorded fleet state
		fleet    string // what the fleet answers for the job
		ended    time.Duration
		stops    int // stops the chase sends to the job over five passes
		recovers bool
	}
	rows := []row{
		{"cancelled, the fleet still running it", protocol.StatusCancelled, "sg-chase-c", "RUNNING", "RUNNING", time.Minute, 3, false},
		{"failed, the fleet still waiting on it", protocol.StatusFailed, "sg-chase-f", "WAITING", "WAITING", time.Minute, 3, false},
		{"a recovery on the cancelled order's robot, running", protocol.StatusInTransit, "sg-chase-r", "RUNNING", "RUNNING", time.Minute, 0, true},
		{"cancelled ten seconds ago", protocol.StatusCancelled, "sg-chase-new", "RUNNING", "RUNNING", 10 * time.Second, 0, false},
		{"cancelled three hours ago", protocol.StatusCancelled, "sg-chase-old", "RUNNING", "RUNNING", 3 * time.Hour, 0, false},
		{"cancelled, its fleet state recorded STOPPED", protocol.StatusCancelled, "sg-chase-stopped", "STOPPED", "RUNNING", time.Minute, 0, false},
		{"cancelled, no job", protocol.StatusCancelled, "", "", "", time.Minute, 0, false},
		{"skipped, the fleet still running it", protocol.StatusSkipped, "sg-chase-s", "RUNNING", "RUNNING", time.Minute, 0, false},
		{"confirmed, the fleet still running it", protocol.StatusConfirmed, "sg-chase-ok", "RUNNING", "RUNNING", time.Minute, 0, false},
	}
	ids := make([]int64, len(rows))
	for i, r := range rows {
		o := &orders.Order{
			EdgeUUID: "chase-rows-" + strconv.Itoa(i), StationUID: "line-1", OrderType: "retrieve",
			Status: protocol.StatusInTransit, Quantity: 1, PayloadCode: sd.Payload.Code, DeliveryNode: sd.LineNode.Name,
		}
		if r.recovers {
			o.SourceIntent, o.RecoversOrderID = dispatch.SourceIntentOnDeck, &ids[0]
		}
		testutil.MustNoErr(t, db.CreateOrder(o), "create "+r.name)
		ids[i] = o.ID
		if r.job != "" {
			testutil.MustNoErr(t, db.UpdateOrderVendor(o.ID, r.job, r.state, "AMR-CHASE"), "vendor "+r.name)
			fl.state[r.job] = r.fleet
		}
		if r.status != protocol.StatusInTransit {
			testdb.SeedOrderStatus(t, db, o.ID, string(r.status), r.name)
		}
		if _, err := db.DB.Exec(`UPDATE orders SET updated_at = $1 WHERE id = $2`, now.Add(-r.ended), o.ID); err != nil {
			t.Fatalf("age %s: %v", r.name, err)
		}
	}

	attempts := map[int64]int{}
	for i := 0; i < 5; i++ {
		eng.chaseUnterminatedOrders(fl, attempts)
	}
	stops := map[string]int{}
	for _, id := range backend.CancelRequests() {
		stops[id]++
	}
	for i, r := range rows {
		if r.job != "" && stops[r.job] != r.stops {
			t.Errorf("%s: the chase stopped its job %d times over five passes, want %d", r.name, stops[r.job], r.stops)
		}
		alerts := 0
		audits, err := db.ListEntityAudit("order", ids[i])
		testutil.MustNoErr(t, err, "audit of "+r.name)
		for _, a := range audits {
			if a.Action == "fleet_still_running" {
				alerts++
			}
		}
		if want := map[bool]int{true: 1, false: 0}[r.stops > 0]; alerts != want {
			t.Errorf("%s: %d still-running alerts, want %d", r.name, alerts, want)
		}
	}

	fl.state["sg-chase-c"] = "STOPPED"
	eng.chaseUnterminatedOrders(fl, attempts)
	if got, err := db.GetOrder(ids[0]); err != nil || got.VendorState != "STOPPED" {
		t.Errorf("the chased row once the fleet ended it: %+v (%v), want its fleet state recorded STOPPED", got, err)
	}

	if _, ok := fleet.Backend(simulator.New()).(fleet.VendorCommander); ok {
		t.Error("the simulator answers for one job now: the chase runs against it, and this pin's last sentence is stale")
	}
}
