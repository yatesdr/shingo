package engine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
	"shingoedge/orders"
	"shingoedge/store/processes"
)

// A keep-staged spot through a changeover: what Start, Preview, Cancel and the
// cutover do at the spot, for every configurable swap mode, both roles, the four
// things Core can say about the spot, the spot as inbound staging or not, and a
// line swapped or added. Each row is one observation string:
//
//	legs=   the changeover's legs at the line, at the spot: lift, drop or -
//	ask     what Core is asked for the spot after the start (spotAsks), - for nothing
//	exp     the episode's expected_orders; n the number of legs
//	prev=   the legs Preview shows, at the spot
//	cancel  what Core is asked for the spot once the changeover is cancelled at once
//	paused  whether the keeper reads paused after the start and after cutover
//
// The legs are named by tokens (pinLegs): D sets down on the spot, R collects
// what it set down there, M fetches from the market. They are the same whatever
// stands on the spot: Core takes the spare as it sends the robots, and decides what
// the spot needs. KS_PIN_PRINT=1 prints what the tree answers.

const pinSpot = "SPOT"

type pinRead string

const (
	readBare    pinRead = "bare"
	readRight   pinRead = "right"
	readWrong   pinRead = "wrong"
	readUnknown pinRead = "unknown"
)

type pinCase struct {
	role      protocol.ClaimRole
	mode      protocol.SwapMode
	read      pinRead
	staging   bool // the spot is the incoming claim's inbound staging
	add       bool // the line is added by the incoming style (no outgoing claim)
	spotRow   *protocol.NodeBinInfo
	queuedRef bool // a keeper refill is queued at the spot when START is pressed
}

func (c pinCase) name() string {
	stg := "spot!=staging"
	if c.staging {
		stg = "spot==staging"
	}
	sit := "swap"
	if c.add {
		sit = "add"
	}
	n := fmt.Sprintf("%s/%s/%s/%s/%s", c.role, c.mode, c.read, stg, sit)
	if c.queuedRef {
		n += "/queued-refill"
	}
	return n
}

// spotRowFor is what Core says stands on the spot. Right is the incoming
// claim's spare: a full of its part for consume, an unstamped empty for
// produce. Wrong is a full of the outgoing part, which neither incoming role
// takes. Unknown is Core not answering for the spot.
func (c pinCase) spotRowFor() (protocol.NodeBinInfo, bool) {
	if c.spotRow != nil {
		return *c.spotRow, true
	}
	switch c.read {
	case readBare:
		return protocol.NodeBinInfo{}, true
	case readRight:
		if c.role == protocol.ClaimRoleConsume {
			return protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-NEW", BinID: 7}, true
		}
		return protocol.NodeBinInfo{Occupied: true, BinID: 7}, true
	case readWrong:
		return protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-OLD", BinID: 7}, true
	}
	return protocol.NodeBinInfo{}, false
}

// pinNodeBinsStub answers node-bins from rows, leaving out the names in omit.
func pinNodeBinsStub(t *testing.T, rows map[string]protocol.NodeBinInfo, omit map[string]bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := []protocol.NodeBinInfo{}
		if r.URL.Path == "/api/telemetry/node-bins" {
			for _, n := range strings.Split(r.URL.Query().Get("nodes"), ",") {
				if n == "" || omit[n] {
					continue
				}
				row := rows[n]
				row.NodeName = n
				out = append(out, row)
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (c pinCase) seed(t *testing.T) *coFixture {
	t.Helper()
	var from []coClaim
	if !c.add {
		from = []coClaim{{"L1", pinSpot, "SRC-OLD", "PART-OLD", c.role, c.mode, true, false}}
	}
	to := []coClaim{{"L1", pinSpot, "SRC-NEW", "PART-NEW", c.role, c.mode, true, false}}
	rows := map[string]protocol.NodeBinInfo{}
	if !c.add {
		rows["L1"] = protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-OLD"}
	}
	omit := map[string]bool{}
	if row, ok := c.spotRowFor(); ok {
		rows[pinSpot] = row
	} else {
		omit[pinSpot] = true
	}
	fx := seedKeepStagedChangeover(t, from, to, rows)
	bridgeCore(t, fx.eng, pinNodeBinsStub(t, rows, omit).URL)
	omitted := []string{}
	for n := range omit {
		omitted = append(omitted, n)
	}
	fx.holdRows(t, rows, omitted...)
	if !c.staging {
		_, err := fx.db.DB.Exec(`UPDATE style_node_claims SET inbound_staging='STAGE' WHERE inbound_staging=?`, pinSpot)
		testutil.MustNoErr(t, err, "move the staging off the spot")
	}
	return fx
}

// pinLegs is what a set of legs does at the spot, as tokens in a fixed order:
//
//	S  takes the spare: a pickup at the spot when no leg sets a carrier down there
//	D  sets a carrier down on the spot
//	R  collects from the spot what a leg set down there: in the same order (a
//	   relay, naming nothing) or, single robot, the swap collecting what its
//	   stage order parked (naming the part, because it is another order)
//	M  fetches from the incoming claim's inbound source (the market)
//
// "-" when the legs neither touch the spot nor fetch from the market.
func pinLegs(steps [][]protocol.ComplexOrderStep) string {
	var lift, drop, market bool
	for _, legSteps := range steps {
		for _, st := range legSteps {
			switch {
			case st.Node == pinSpot && st.Action == protocol.ActionPickup:
				lift = true
			case st.Node == pinSpot && st.Action == protocol.ActionDropoff:
				drop = true
			case st.Node == "SRC-NEW" && st.Action == protocol.ActionPickup:
				market = true
			}
		}
	}
	var out []string
	for _, tok := range []struct {
		on bool
		s  string
	}{{lift && !drop, "S"}, {drop, "D"}, {lift && drop, "R"}, {market, "M"}} {
		if tok.on {
			out = append(out, tok.s)
		}
	}
	if len(out) == 0 {
		return "-"
	}
	return strings.Join(out, "+")
}

// pinAsks is what Core is asked for the spot after a sweep, "-" for nothing.
func pinAsks(t *testing.T, fx *coFixture) string {
	t.Helper()
	fx.eng.sweepCellLevels()
	if asks := spotAsks(t, fx.eng, pinSpot); len(asks) != 0 {
		return strings.Join(asks, ", ")
	}
	return "-"
}

// pinLegSteps is every live order of the changeover but the spot's own traffic:
// a complex leg by its steps, a plain order as its pickup and its dropoff.
func pinLegSteps(t *testing.T, fx *coFixture) [][]protocol.ComplexOrderStep {
	t.Helper()
	live, err := fx.db.ListActiveOrders()
	testutil.MustNoErr(t, err, "orders")
	var out [][]protocol.ComplexOrderStep
	for _, o := range live {
		if o.OrderType != orders.TypeComplex {
			if o.DeliveryNode == pinSpot || o.SourceNode == pinSpot {
				continue // Core's order for the spot
			}
			out = append(out, []protocol.ComplexOrderStep{
				{Action: protocol.ActionPickup, Node: o.SourceNode, PayloadCode: o.PayloadCode},
				{Action: protocol.ActionDropoff, Node: o.DeliveryNode},
			})
			continue
		}
		steps, err := fx.eng.storedStepsOf(o.ID)
		testutil.MustNoErr(t, err, "steps")
		out = append(out, steps)
	}
	return out
}

// pinPaused is whether the keep-staged keeper at L1 is held, as its pass reads
// it (processes.KeepStagedState, domain.KeepStagedHeld).
func pinPaused(t *testing.T, fx *coFixture) bool {
	t.Helper()
	st, lineOff, err := processes.KeepStagedState(fx.db.DB, fx.nodeIDs["L1"])
	testutil.MustNoErr(t, err, "the keep-staged row")
	return domain.KeepStagedHeld(st, lineOff, fx.eng.reconcilerClock().Now()).Holds()
}

// queueKeeperRefill is Core's refill of line's spot, asked for the outgoing claim
// and queued when START is pressed.
func queueKeeperRefill(t *testing.T, fx *coFixture, line string) {
	t.Helper()
	p, err := fx.db.GetProcess(fx.processID)
	testutil.MustNoErr(t, err, "process")
	claim, err := fx.db.GetStyleNodeClaimByNode(*p.ActiveStyleID, line)
	testutil.MustNoErr(t, err, "outgoing claim")
	spotOrder(t, fx.eng, "core-refill-"+line, protocol.OrderProjection{RetrieveEmpty: carriesEmpty(claim),
		SourceNode: claim.InboundSource, DeliveryNode: claim.KeepStagedNode, PayloadCode: claim.PayloadCode,
		OriginClass: protocol.OriginClassNoDemand})
}

// cutOver finishes every task and leg and cuts over.
func cutOver(t *testing.T, fx *coFixture, coID int64) {
	t.Helper()
	tasks, err := fx.db.ListChangeoverNodeTasks(coID)
	testutil.MustNoErr(t, err, "tasks")
	for _, task := range tasks {
		testutil.MustNoErr(t, fx.db.UpdateChangeoverNodeTaskState(task.ID, domain.NodeTaskSwitched), "task done")
		for _, id := range []*int64{task.NextMaterialOrderID, task.OldMaterialReleaseOrderID} {
			if id != nil {
				testutil.MustNoErr(t, fx.db.UpdateOrderStatus(*id, string(protocol.StatusConfirmed)), "leg done")
			}
		}
	}
	testutil.MustNoErr(t, fx.eng.CompleteProcessProductionCutover(fx.processID), "cutover")
}

// observe runs the case three times — Start then cutover, Start then Cancel, and
// Preview — each on a fresh fixture, and returns the row.
func (c pinCase) observe(t *testing.T) string {
	t.Helper()
	// Preview.
	pv := c.seed(t)
	prev := "refused"
	if plan, err := pv.eng.PreviewChangeoverPlan(pv.processID, pv.toStyleID); err == nil {
		var steps [][]protocol.ComplexOrderStep
		for _, a := range plan.Actions {
			for _, spec := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
				steps = append(steps, pinSpecSteps(spec))
			}
		}
		prev = pinLegs(steps)
	}

	// Start, then cutover.
	fx := c.seed(t)
	if c.queuedRef {
		queueKeeperRefill(t, fx, "L1")
	}
	co, err := fx.eng.StartProcessChangeover(fx.processID, fx.toStyleID, "test", "pin")
	if err != nil {
		return "start refused | prev " + prev
	}
	steps := pinLegSteps(t, fx)
	asks := pinAsks(t, fx)
	open, err := fx.db.GetOpenDemandOrigin(protocol.ChangeoverEpisodeKey(fx.eng.cfg.StationID(), co.ID))
	testutil.MustNoErr(t, err, "episode")
	exp := -1
	if open != nil && open.ExpectedOrders != nil {
		exp = *open.ExpectedOrders
	}
	pausedStart := pinPaused(t, fx)
	cutOver(t, fx, co.ID)
	pausedCut := pinPaused(t, fx)

	// Start, then cancel at once.
	cx := c.seed(t)
	if c.queuedRef {
		queueKeeperRefill(t, cx, "L1")
	}
	_, err = cx.eng.StartProcessChangeover(cx.processID, cx.toStyleID, "test", "pin")
	testutil.MustNoErr(t, err, "start for the cancel")
	takeSpareAsks(t, cx.eng, protocol.SpareKeepResponse{})
	testutil.MustNoErr(t, cx.eng.CancelProcessChangeover(cx.processID), "cancel")
	after := pinAsks(t, cx)

	yn := map[bool]string{true: "y", false: "n"}
	return fmt.Sprintf("legs=%s ask=%s exp=%d n=%d | prev %s | cancel ask=%s | paused start=%s cut=%s",
		pinLegs(steps), asks, exp, len(steps), prev, after, yn[pausedStart], yn[pausedCut])
}

// pinSpecSteps is a planned leg's steps, a plain retrieve as its pickup and
// dropoff, as pinLegSteps reads a created one.
func pinSpecSteps(spec *changeover.OrderSpec) []protocol.ComplexOrderStep {
	if spec != nil && spec.Retrieve != nil {
		return []protocol.ComplexOrderStep{
			{Action: protocol.ActionPickup, Node: spec.Retrieve.SourceNode, PayloadCode: spec.Retrieve.PayloadCode},
			{Action: protocol.ActionDropoff, Node: spec.Retrieve.DeliveryNode},
		}
	}
	return specSteps(spec)
}

// pinCases is every shape: the configurable modes, both roles, the four reads,
// the spot as staging where the mode stages, swap and add.
func pinCases() []pinCase {
	var out []pinCase
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, mode := range protocol.ConfigurableSwapModes() {
			stagings := []bool{true, false}
			if mode == protocol.SwapModeSequential || mode == protocol.SwapModeTwoRobotPressIndex {
				stagings = []bool{false} // no staging hop in these modes
			}
			for _, staging := range stagings {
				for _, read := range []pinRead{readBare, readRight, readWrong, readUnknown} {
					for _, add := range []bool{false, true} {
						out = append(out, pinCase{role: role, mode: mode, read: read, staging: staging, add: add})
					}
				}
			}
		}
	}
	return out
}

// TestKeepStagedChangeover_EveryShapePin is the characterisation: each shape's
// row as the tree answers it.
func TestKeepStagedChangeover_EveryShapePin(t *testing.T) {
	t.Parallel()
	cases := map[string]pinCase{}
	for _, c := range pinCases() {
		cases[c.name()] = c
	}
	for _, c := range pinExtraCases() {
		cases[c.name()] = c
	}
	if os.Getenv("KS_PIN_PRINT") != "" {
		for name, c := range cases {
			fmt.Printf("PIN\t%s\t%s\n", name, c.observe(t))
		}
		return
	}
	for name, want := range keepStagedChangeoverPin {
		c, ok := cases[name]
		if !ok {
			t.Errorf("pin row %q names no case", name)
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := c.observe(t); got != want {
				t.Errorf("\n got  %s\n want %s", got, want)
			}
		})
	}
	if len(keepStagedChangeoverPin) != len(cases) {
		t.Errorf("%d pin rows for %d cases", len(keepStagedChangeoverPin), len(cases))
	}
}

// pinExtraCases are the shapes the matrix does not reach.
func pinExtraCases() []pinCase {
	empty := protocol.NodeBinInfo{Occupied: true, BinID: 137}
	out := []pinCase{
		// SPR ALN_011: a consume incoming claim, an unstamped empty on the spot,
		// which is the inbound staging. The spare is wrong for the claim, so the spot
		// is asked for, and the swap is the one every other spot gets (D+R+M).
		{role: protocol.ClaimRoleConsume, mode: protocol.SwapModeTwoRobot, read: "empty-0831", staging: true, spotRow: &empty},
	}
	// A START that aborts the keeper's queued refill, every mode: is the keeper
	// paused afterwards?
	for _, mode := range protocol.ConfigurableSwapModes() {
		out = append(out, pinCase{role: protocol.ClaimRoleProduce, mode: mode, read: readBare, queuedRef: true,
			staging: mode == protocol.SwapModeTwoRobot || mode == protocol.SwapModeSingleRobot})
	}
	return out
}

// keepStagedChangeoverPin is each case's row, by case name.
var keepStagedChangeoverPin = map[string]string{
	"consume/sequential/bare/spot!=staging/add":                           "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/sequential/bare/spot!=staging/swap":                          "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/sequential/right/spot!=staging/add":                          "legs=M ask=- exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/sequential/right/spot!=staging/swap":                         "legs=M ask=- exp=1 n=1 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/sequential/unknown/spot!=staging/add":                        "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/sequential/unknown/spot!=staging/swap":                       "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/sequential/wrong/spot!=staging/add":                          "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/sequential/wrong/spot!=staging/swap":                         "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=- | paused start=n cut=n",
	"consume/single_robot/bare/spot!=staging/add":                         "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/single_robot/bare/spot!=staging/swap":                        "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/single_robot/bare/spot==staging/add":                         "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/single_robot/bare/spot==staging/swap":                        "legs=D+R+M ask=keep PART-NEW for L1 exp=1 n=1 | prev D+R+M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/single_robot/right/spot!=staging/add":                        "legs=M ask=- exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/single_robot/right/spot!=staging/swap":                       "legs=M ask=- exp=1 n=1 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/single_robot/right/spot==staging/add":                        "legs=M ask=- exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/single_robot/right/spot==staging/swap":                       "legs=D+R+M ask=- exp=1 n=1 | prev D+R+M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/single_robot/unknown/spot!=staging/add":                      "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/single_robot/unknown/spot!=staging/swap":                     "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/single_robot/unknown/spot==staging/add":                      "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/single_robot/unknown/spot==staging/swap":                     "legs=D+R+M ask=keep PART-NEW for L1 exp=1 n=1 | prev D+R+M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/single_robot/wrong/spot!=staging/add":                        "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/single_robot/wrong/spot!=staging/swap":                       "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=- | paused start=n cut=n",
	"consume/single_robot/wrong/spot==staging/add":                        "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/single_robot/wrong/spot==staging/swap":                       "legs=D+R+M ask=keep PART-NEW for L1 exp=1 n=1 | prev D+R+M | cancel ask=- | paused start=n cut=n",
	"consume/two_robot/bare/spot!=staging/add":                            "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/two_robot/bare/spot!=staging/swap":                           "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/two_robot/bare/spot==staging/add":                            "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/two_robot/bare/spot==staging/swap":                           "legs=D+R+M ask=keep PART-NEW for L1 exp=2 n=2 | prev D+R+M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/two_robot/empty-0831/spot==staging/swap":                     "legs=D+R+M ask=keep PART-NEW for L1 exp=2 n=2 | prev D+R+M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/two_robot/right/spot!=staging/add":                           "legs=M ask=- exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/two_robot/right/spot!=staging/swap":                          "legs=M ask=- exp=2 n=2 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/two_robot/right/spot==staging/add":                           "legs=M ask=- exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/two_robot/right/spot==staging/swap":                          "legs=D+R+M ask=- exp=2 n=2 | prev D+R+M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/two_robot/unknown/spot!=staging/add":                         "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/two_robot/unknown/spot!=staging/swap":                        "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/two_robot/unknown/spot==staging/add":                         "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/two_robot/unknown/spot==staging/swap":                        "legs=D+R+M ask=keep PART-NEW for L1 exp=2 n=2 | prev D+R+M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/two_robot/wrong/spot!=staging/add":                           "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/two_robot/wrong/spot!=staging/swap":                          "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=- | paused start=n cut=n",
	"consume/two_robot/wrong/spot==staging/add":                           "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/two_robot/wrong/spot==staging/swap":                          "legs=D+R+M ask=keep PART-NEW for L1 exp=2 n=2 | prev D+R+M | cancel ask=- | paused start=n cut=n",
	"consume/two_robot_press_index/bare/spot!=staging/add":                "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/two_robot_press_index/bare/spot!=staging/swap":               "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/two_robot_press_index/right/spot!=staging/add":               "legs=M ask=- exp=2 n=2 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/two_robot_press_index/right/spot!=staging/swap":              "legs=M ask=- exp=2 n=2 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/two_robot_press_index/unknown/spot!=staging/add":             "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/two_robot_press_index/unknown/spot!=staging/swap":            "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"consume/two_robot_press_index/wrong/spot!=staging/add":               "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"consume/two_robot_press_index/wrong/spot!=staging/swap":              "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=- | paused start=n cut=n",
	"produce/sequential/bare/spot!=staging/add":                           "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/sequential/bare/spot!=staging/swap":                          "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/sequential/bare/spot!=staging/swap/queued-refill":            "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/sequential/right/spot!=staging/add":                          "legs=M ask=- exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/sequential/right/spot!=staging/swap":                         "legs=M ask=- exp=1 n=1 | prev M | cancel ask=- | paused start=n cut=n",
	"produce/sequential/unknown/spot!=staging/add":                        "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/sequential/unknown/spot!=staging/swap":                       "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/sequential/wrong/spot!=staging/add":                          "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/sequential/wrong/spot!=staging/swap":                         "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/single_robot/bare/spot!=staging/add":                         "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/single_robot/bare/spot!=staging/swap":                        "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/single_robot/bare/spot==staging/add":                         "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/single_robot/bare/spot==staging/swap":                        "legs=D+R+M ask=keep PART-NEW for L1 exp=1 n=1 | prev D+R+M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/single_robot/bare/spot==staging/swap/queued-refill":          "legs=D+R+M ask=keep PART-NEW for L1 exp=1 n=1 | prev D+R+M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/single_robot/right/spot!=staging/add":                        "legs=M ask=- exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/single_robot/right/spot!=staging/swap":                       "legs=M ask=- exp=1 n=1 | prev M | cancel ask=- | paused start=n cut=n",
	"produce/single_robot/right/spot==staging/add":                        "legs=M ask=- exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/single_robot/right/spot==staging/swap":                       "legs=D+R+M ask=- exp=1 n=1 | prev D+R+M | cancel ask=- | paused start=n cut=n",
	"produce/single_robot/unknown/spot!=staging/add":                      "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/single_robot/unknown/spot!=staging/swap":                     "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/single_robot/unknown/spot==staging/add":                      "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/single_robot/unknown/spot==staging/swap":                     "legs=D+R+M ask=keep PART-NEW for L1 exp=1 n=1 | prev D+R+M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/single_robot/wrong/spot!=staging/add":                        "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/single_robot/wrong/spot!=staging/swap":                       "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/single_robot/wrong/spot==staging/add":                        "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/single_robot/wrong/spot==staging/swap":                       "legs=D+R+M ask=keep PART-NEW for L1 exp=1 n=1 | prev D+R+M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/two_robot/bare/spot!=staging/add":                            "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/two_robot/bare/spot!=staging/swap":                           "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/two_robot/bare/spot==staging/add":                            "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/two_robot/bare/spot==staging/swap":                           "legs=D+R+M ask=keep PART-NEW for L1 exp=2 n=2 | prev D+R+M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/two_robot/bare/spot==staging/swap/queued-refill":             "legs=D+R+M ask=keep PART-NEW for L1 exp=2 n=2 | prev D+R+M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/two_robot/right/spot!=staging/add":                           "legs=M ask=- exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/two_robot/right/spot!=staging/swap":                          "legs=M ask=- exp=2 n=2 | prev M | cancel ask=- | paused start=n cut=n",
	"produce/two_robot/right/spot==staging/add":                           "legs=M ask=- exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/two_robot/right/spot==staging/swap":                          "legs=D+R+M ask=- exp=2 n=2 | prev D+R+M | cancel ask=- | paused start=n cut=n",
	"produce/two_robot/unknown/spot!=staging/add":                         "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/two_robot/unknown/spot!=staging/swap":                        "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/two_robot/unknown/spot==staging/add":                         "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/two_robot/unknown/spot==staging/swap":                        "legs=D+R+M ask=keep PART-NEW for L1 exp=2 n=2 | prev D+R+M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/two_robot/wrong/spot!=staging/add":                           "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/two_robot/wrong/spot!=staging/swap":                          "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/two_robot/wrong/spot==staging/add":                           "legs=M ask=keep PART-NEW for L1 exp=1 n=1 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/two_robot/wrong/spot==staging/swap":                          "legs=D+R+M ask=keep PART-NEW for L1 exp=2 n=2 | prev D+R+M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/two_robot_press_index/bare/spot!=staging/add":                "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/two_robot_press_index/bare/spot!=staging/swap":               "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/two_robot_press_index/bare/spot!=staging/swap/queued-refill": "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/two_robot_press_index/right/spot!=staging/add":               "legs=M ask=- exp=2 n=2 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/two_robot_press_index/right/spot!=staging/swap":              "legs=M ask=- exp=2 n=2 | prev M | cancel ask=- | paused start=n cut=n",
	"produce/two_robot_press_index/unknown/spot!=staging/add":             "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/two_robot_press_index/unknown/spot!=staging/swap":            "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
	"produce/two_robot_press_index/wrong/spot!=staging/add":               "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=left by L1 | paused start=n cut=n",
	"produce/two_robot_press_index/wrong/spot!=staging/swap":              "legs=M ask=keep PART-NEW for L1 exp=2 n=2 | prev M | cancel ask=keep PART-OLD for L1 | paused start=n cut=n",
}
