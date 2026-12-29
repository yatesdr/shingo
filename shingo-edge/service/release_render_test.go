package service

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/internal/testdb"
	"shingoedge/release"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

func iptr(v int) *int { return &v }

// shortTile builds one station with one produce tile, its active style's claim
// strict or not with a pack tolerance of pct, the part's catalog pack 132 and
// the seat counted at count, and returns the tile as the station's JSON
// carries it.
func shortTile(t *testing.T, strict bool, pct, count int) map[string]any {
	t.Helper()
	db := testdb.Open(t)
	processID, err := db.CreateProcess("SYN-FG-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	stationID, err := db.CreateOperatorStation(stations.Input{ProcessID: processID, Code: "SYN-FG-ST", Name: "FG", Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "station")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{ProcessID: processID, OperatorStationID: &stationID,
		CoreNodeName: "SYN-FG-1", Code: "FG1", Name: "FG 1", Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "node")
	styleID, err := db.CreateStyle("SYN-STYLE", "", processID)
	testutil.MustNoErr(t, err, "style")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &styleID), "active style")
	if _, err := db.Exec(`INSERT INTO payload_catalog (id, name, code, uop_capacity) VALUES (1, 'SYN-PART-132', 'SYN-PART-132', 132)`); err != nil {
		t.Fatalf("catalog: %v", err)
	}
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "SYN-FG-1", Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeTwoRobot,
		PayloadCode: "SYN-PART-132", InboundStaging: "SYN-STG", InboundSource: "SYN-SRC", OutboundDestination: "SYN-DOCK",
		StrictPack: strict, PackTolerancePct: pct,
	}); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := db.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("runtime: %v", err)
	}
	testutil.MustNoErr(t, db.UpdateProcessNodeUOP(nodeID, count), "count")
	view, err := NewStationService(db).BuildView(context.Background(), stationID)
	testutil.MustNoErr(t, err, "BuildView")
	for i := range view.Nodes {
		if view.Nodes[i].Node.ID != nodeID {
			continue
		}
		raw, err := json.Marshal(view.Nodes[i])
		testutil.MustNoErr(t, err, "marshal tile")
		out := map[string]any{}
		testutil.MustNoErr(t, json.Unmarshal(raw, &out), "read tile")
		return out
	}
	t.Fatal("the tile is missing from its station")
	return nil
}

// TestBuildView_ReleaseShort pins what a produce tile tells the board about a
// short release: the RELEASE button's label reads the tile, and the stamp at
// the release reads the claim, through the one helper
// (NodeClaim.ReleaseShort). Pinned before the tolerance existed, when no tile
// said anything; now a strict tile short of its pack and outside its
// tolerance carries release_short, and every other tile carries nothing.
func TestBuildView_ReleaseShort(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		strict bool
		pct    int
		count  int
		want   any
	}{
		{"strict, no tolerance, 113 of 132", true, 0, 113, true},
		{"strict, 5% (T 6), 113 of 132", true, 5, 113, true},
		{"strict, 5% (T 6), 128 of 132", true, 5, 128, nil},
		{"strict, no tolerance, 128 of 132", true, 0, 128, true},
		{"strict, at the pack", true, 5, 132, nil},
		{"strict, empty", true, 5, 0, nil},
		{"not strict, 113 of 132", false, 5, 113, nil},
	} {
		tile := shortTile(t, c.strict, c.pct, c.count)
		if got := tile["release_short"]; got != c.want {
			t.Errorf("%s: release_short = %v, want %v", c.name, got, c.want)
		}
		// The claim rides the tile: its tolerance costs bytes only when set.
		claim, _ := tile["active_claim"].(map[string]any)
		got, has := claim["pack_tolerance_pct"]
		if c.pct == 0 && has {
			t.Errorf("%s: active_claim carries pack_tolerance_pct = %v with none set", c.name, got)
		}
		if c.pct != 0 && got != float64(c.pct) {
			t.Errorf("%s: active_claim pack_tolerance_pct = %v, want %d", c.name, got, c.pct)
		}
	}
}

// TestReleasePurposes: the board's buttons come from the rows the view holds.
// Each case is a node's live legs; the want is what the tile renders.
func TestReleasePurposes(t *testing.T) {
	t.Parallel()
	co := `{"purposes":["ready","tooling_done"]}`
	swap := `{"purposes":["swap"]}`
	leg := func(status protocol.Status, wait *int, kind, facts, intent string) orders.Order {
		return orders.Order{Status: status, StationWait: wait, WaitKind: kind, ReleaseFacts: facts, ReleaseIntent: intent}
	}
	st := protocol.WaitKindStation
	for _, c := range []struct {
		name string
		legs []orders.Order
		want []domain.ReleasePurpose
	}{
		{"a changeover evac parked at ready", []orders.Order{leg(protocol.StatusStaged, iptr(0), st, co, "")},
			[]domain.ReleasePurpose{{Purpose: "ready", Ready: true}}},
		{"parked at tooling done: the button says so", []orders.Order{leg(protocol.StatusStaged, iptr(1), st, co, "")},
			[]domain.ReleasePurpose{{Purpose: "tooling_done", Ready: true}}},
		{"released at ready and driving on to tooling done: present, not ready",
			[]orders.Order{leg(protocol.StatusInTransit, iptr(0), st, co, `{"station_wait":0,"sent_at":"x"}`)},
			[]domain.ReleasePurpose{{Purpose: "tooling_done"}}},
		{"at a lane wait: present, not ready", []orders.Order{leg(protocol.StatusStaged, nil, protocol.WaitKindLane, swap, "")},
			[]domain.ReleasePurpose{{Purpose: "swap"}}},
		{"not yet moving: present, not ready", []orders.Order{leg(protocol.StatusDispatched, nil, "", swap, "")},
			[]domain.ReleasePurpose{{Purpose: "swap"}}},
		{"two purposes at one node, in the order owed", []orders.Order{
			leg(protocol.StatusStaged, iptr(0), st, swap, ""), leg(protocol.StatusStaged, iptr(1), st, co, "")},
			[]domain.ReleasePurpose{{Purpose: "tooling_done", Ready: true}, {Purpose: "swap", Ready: true}}},
		{"past its last wait, terminal, or no stored facts: nothing", []orders.Order{
			leg(protocol.StatusInTransit, iptr(0), st, swap, `{"station_wait":0,"sent_at":"x"}`),
			leg(protocol.StatusConfirmed, iptr(0), st, swap, ""),
			leg(protocol.StatusStaged, iptr(0), st, "", "")}, nil},
	} {
		if got := releasePurposes(c.legs); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

// TestReleaseOffers_EachButtonGetsItsReleasesOffer: each release the tile can
// open carries the offer of the legs it releases (release.OfferFor over
// their facts, merged), and the changeover RELEASE carries one only where the
// tile draws it: a ready purpose but swap, at a node its task changes. What
// each offer holds is TestOfferGolden's; this pins which facts reach it.
func TestReleaseOffers_EachButtonGetsItsReleasesOffer(t *testing.T) {
	t.Parallel()
	const node = "SYN-LINE"
	nodeID, other := int64(12), int64(13)
	st := protocol.WaitKindStation
	// A one-robot held part change: READY lifts the line's cart, TOOLING DONE
	// sets the waiting bin down. A swap supply sets its bin down.
	held := `{"purposes":["ready","tooling_done"],"releases":[{"lifts":{"SYN-LINE":2}},{"sets_down":["SYN-LINE"]}]}`
	supply := `{"purposes":["swap"],"releases":[{"sets_down":["SYN-LINE"]}]}`
	evac := `{"purposes":["swap"],"releases":[{"lifts":{"SYN-LINE":2}}]}`
	leg := func(id int64, at int, facts string) orders.Order {
		return orders.Order{ID: id, ProcessNodeID: &nodeID, Status: protocol.StatusStaged, StationWait: iptr(at),
			WaitKind: st, ReleaseFacts: facts}
	}
	rows := func(legs []orders.Order, named []int64, changes bool) ReleaseOfferRows {
		co := map[int64]bool{}
		for _, id := range named {
			co[id] = true
		}
		return ReleaseOfferRows{NodeID: nodeID, CoreNode: node, Seat: release.OfferFacts{Role: protocol.ClaimRoleConsume,
			Parts: []string{"SYN-PART"}, Count: iptr(30)}, Legs: legs, Changeover: co, TaskChanges: changes}
	}
	say := func(o *release.Offer) string {
		if o == nil {
			return "-"
		}
		return fmt.Sprintf("%s pull=%v count=%v %v", o.Header, o.Pull, o.Count, o.Buttons)
	}
	for _, c := range []struct {
		name string
		rows ReleaseOfferRows
		want map[string]string // "purpose:<p>", "pair", or an order ID
	}{
		{"held part change at TOOLING DONE: it sets the bin down and lifts nothing",
			rows([]orders.Order{leg(41, 1, held)}, []int64{41}, true), map[string]string{
				"purpose:tooling_done": "sets_down pull=false count=false [release]",
				"41":                   "sets_down pull=false count=false [release]",
				"pair":                 "sets_down pull=false count=false [release]"}},
		{"held part change at READY: the line's cart goes back with its count",
			rows([]orders.Order{leg(41, 0, held)}, []int64{41}, true), map[string]string{
				"purpose:ready": "returns pull=false count=true [release_partial bin_empty]",
				"41":            "returns pull=false count=true [release_partial bin_empty]"}},
		{"the task leaves the node unchanged: no changeover RELEASE, the legs' own offers stay",
			rows([]orders.Order{leg(41, 1, held)}, nil, false), map[string]string{
				"purpose:tooling_done": "-",
				"41":                   "steady pull=true count=true [release_partial bin_empty]"}},
		{"steady swap pair: swap draws no changeover RELEASE; each leg and the pair offer PULL PARTS",
			rows([]orders.Order{leg(51, 0, evac), leg(52, 0, supply)}, nil, true), map[string]string{
				"purpose:swap": "-",
				"51":           "steady pull=true count=true [release_partial bin_empty]",
				"52":           "steady pull=true count=true [release_partial bin_empty]",
				"pair":         "steady pull=true count=true [release_partial bin_empty]"}},
		{"changeover pair: the evac lifts, the supply sets down; the pair merges them",
			rows([]orders.Order{leg(51, 0, evac), leg(52, 0, supply)}, []int64{51, 52}, true), map[string]string{
				"51":   "returns pull=false count=true [release_partial bin_empty]",
				"52":   "sets_down pull=false count=false [release]",
				"pair": "returns pull=false count=true [release_partial bin_empty]"}},
		{"another node's order on the tile is not this node's release",
			rows([]orders.Order{{ID: 61, ProcessNodeID: &other, Status: protocol.StatusStaged, StationWait: iptr(0),
				WaitKind: st, ReleaseFacts: supply}}, []int64{61}, true), map[string]string{
				"61": "-", "pair": "-"}},
	} {
		purposes, offers := ReleaseOffers(c.rows, releasePurposes(c.rows.Legs))
		for key, want := range c.want {
			var got *release.Offer
			if p, ok := strings.CutPrefix(key, "purpose:"); ok {
				for i := range purposes {
					if purposes[i].Purpose == p {
						got = purposes[i].Offer
					}
				}
			} else if o, ok := offers[key]; ok {
				got = &o
			}
			if say(got) != want {
				t.Errorf("%s: %s offers %q, want %q", c.name, key, say(got), want)
			}
		}
	}
	// The seat with no runtime row: the count is unknown, not 0.
	r := rows([]orders.Order{leg(41, 0, supply)}, nil, false)
	r.Seat.Count = nil
	if _, offers := ReleaseOffers(r, nil); !offers["41"].Asks || offers["41"].Count {
		t.Errorf("no runtime row: offer %+v, want one that asks and keys no count", offers["41"])
	}
}

// L9: the tile reads every live leg's sentence at the node, not only the
// runtime's active order's: a remembered release is held, amber only when Core
// refused one.
func TestReleasePress(t *testing.T) {
	t.Parallel()
	held := orders.Order{Status: protocol.StatusStaged, ReleaseHeld: "waiting for the bin on SYN-PRESS to be lifted", ReleaseIntent: "{}"}
	refused := orders.Order{Status: protocol.StatusStaged, ReleaseHeld: "RELEASE refused: the robot is elsewhere"}
	quiet := []orders.Order{{Status: protocol.StatusCancelled, ReleaseHeld: "an ended leg says nothing"}, {Status: protocol.StatusInTransit}}
	if got := releasePress(quiet); got != nil {
		t.Errorf("no leg has one: %+v, want nothing", got)
	}
	pressed := release.Intent{PressedAt: time.Now()}
	raw, err := pressed.Encode()
	testutil.MustNoErr(t, err, "encode")
	timed := held
	timed.ReleaseIntent = raw
	at := "RELEASE at " + pressed.PressedAt.Format("15:04") + " held"
	if got := releasePress([]orders.Order{timed}); got == nil || got.Text != at+": waiting for the bin on SYN-PRESS to be lifted" {
		t.Errorf("a press whose time is kept = %+v, want it said", got)
	}
	// Remembered, and nothing has said yet what holds it: the button is gone, so
	// the press is said all the same.
	timed.ReleaseHeld, timed.ReleaseWaits = "", true
	if got := releasePress([]orders.Order{timed}); got == nil || got.Text != at {
		t.Errorf("a press with no reason yet = %+v, want %q", got, at)
	}
	const says = "RELEASE held: waiting for the bin on SYN-PRESS to be lifted"
	if got := releasePress(append(quiet, held, held)); got == nil || *got != (domain.TilePress{Text: says}) {
		t.Errorf("held = %+v, want %q", got, says)
	}
	want := domain.TilePress{Text: says + "; RELEASE refused: the robot is elsewhere", Refused: true}
	if got := releasePress([]orders.Order{held, refused, held}); got == nil || *got != want {
		t.Errorf("one held, one refused = %+v, want %+v", got, want)
	}
}
