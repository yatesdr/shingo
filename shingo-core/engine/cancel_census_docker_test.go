//go:build docker

package engine

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/comingvectors"
	"shingocore/dispatch"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/fleet"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/plantclaims"
)

// censusLegsPath is the Edge's second case file, the legs vectors.json does not
// hold, read by its path as the Edge writes it.
var censusLegsPath = filepath.Join("..", "..", "shared", "comingvectors", "legs.json")

// censusRobot is the robot every case's order runs on.
const censusRobot = "AMR-CC"

// The fixture's places as its claims name them (censusRun.fixtures): the
// process's one position, and the inbound source and outbound destination of
// every part it runs, store groups of two slots.
const (
	censusLine     = "LINE"
	censusInbound  = "IN"
	censusOutbound = "OUT"
)

// censusBin is one bin of a case through a drive: the node it stood on at the
// start (origin), the place its order's plan last sets it down (lastDrop, ""
// for none), the kept spot its fetch names (spot, "" for none), the node the
// ledger had it on at the cut and Core's per-bin read there
// (store.DB.OrderCartTrips), and the ledger's row of it at the end.
type censusBin struct {
	label, origin, lastDrop, spot, atCut string
	trip                                 domain.Trip
	end                                  bins.Bin
}

// censusRun drives one case's order on its own engine.
type censusRun struct {
	*pinRig
	c        comingvectors.Case
	uuid     string
	robot    fleet.RobotStatus
	carrying int
	cuts     []string
	cutAt    int
	row      string
	// bins is the case's bins, as pinRig.carts names them.
	bins []*censusBin
	// trip is Core's answer at the cut to where the order's bin is
	// (store.DB.OrderTrips), the read the cancel's refusal asks, then each
	// bin's (store.DB.OrderCartTrips). moved: that read named a bin carried
	// or set down short, the bins a redirect home takes.
	trip  string
	moved bool
	// ended is the order's row at the end; others every other order Core made.
	ended  *orders.Order
	others []*orders.Order
	// redirect drives the redirect home at the cut in place of the cancel, or,
	// act set, a changeover's act, which redirects or cancels (byChangeover);
	// redirected is what it answered and whether the rows matched the steps,
	// verdict its verdict, and onLine each step of its new rest that sets a
	// bin on the line.
	redirect   bool
	act        func(orderID int64) (dispatch.RedirectVerdict, string)
	redirected string
	verdict    dispatch.RedirectVerdict
	onLine     []string
	// at, when set, runs at the cut in place of the cancel, given its name;
	// true stops the drive there.
	at func(cut string) bool
}

// censusNotDriven names the cases the census cannot drive, and why. Every
// other case is driven.
var censusNotDriven = map[string]string{
	"complex/steps never stored (a row Core projected)": "Core's intake refuses a complex order with no steps; Core never holds this row",
	"plain/store to the outbound":                       "nothing mints a store order (protocol.OrderTypeStore); Core's intake makes no row of one",
}

// TestCancelCensus_WhereEachBinEnds cancels every order the Edge's builders write (shared/comingvectors, kept
// whole by the Edge's TestComingVectors_EveryLegBuilderIsACase) at every cut a robot can stand on it once it
// has done something (censusRun.drive), and checks where each bin ends (censusRun.walked, cancelled,
// redirectedHome). A walk to the order's end names the cuts; each then runs:
//
//	drive through the simulator, the deck and the carried-bin watch per block
//	note each bin and Core's per-bin read; send the station's cancel (Intent)
//	  where a station waits and a bin had moved, a second drive redirects home
//	  instead (censusRun.redirectAndRecord); where none had, the redirect is
//	  this cancel and is not driven (dispatch.Dispatcher.RedirectHome cancels
//	  an order that moved no bin: TestRedirectHome_TheActByWhereEachBinIs)
//	  where the cancel left the right spare on its kept spot, a changeover's
//	  START and its CANCEL each act there instead, and take it home
//	robot at rest; carried-bin watch, stranded sweep, watch again
//	record each bin's node, holder and lost mark, and every order Core made
//
// A failed check is a change in where a cancel or redirect leaves a bin: fix the code, or censusHome where the
// rules of home changed (dispatch bin_home.go).
// cost: 489 leaves, each its own cloned database, driven block by block: where a bin ends is the cancel, the
// watch and the sweep together, on every order at every cut.
func TestCancelCensus_WhereEachBinEnds(t *testing.T) {
	t.Parallel()
	cases := censusCases(t)
	var mu sync.Mutex
	arms := map[string]int{}
	judge := func(t *testing.T, cr *censusRun, check func() ([]string, []string)) {
		t.Helper()
		bad, met := check()
		for _, b := range bad {
			t.Errorf("%s\n    the drive: %s", b, cr.row)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, m := range met {
			arms[m]++
		}
	}
	// Each drive is a parallel subtest on a database, an engine and a fleet of
	// its own, sharing nothing mutable. First each case walked to its end,
	// which names its cuts; then each cut; then the redirect at each station
	// wait where the cut's cancel found a bin had moved.
	walked := map[string][]string{}
	t.Run("walk", func(t *testing.T) {
		for _, c := range cases {
			if _, ok := censusNotDriven[c.Name]; ok {
				continue
			}
			t.Run(c.Name, func(t *testing.T) {
				t.Parallel()
				cr := driveCensus(t, c, -1, false)
				judge(t, cr, cr.walked)
				mu.Lock()
				walked[c.Name] = cr.cuts
				mu.Unlock()
			})
		}
	})
	type stationCut struct {
		c   comingvectors.Case
		i   int
		cut string
	}
	var stations, spared []stationCut
	moved := map[string]bool{}
	t.Run("cut", func(t *testing.T) {
		for _, c := range cases {
			for i, cut := range walked[c.Name] {
				at := stationCut{c, i, cut}
				if strings.HasSuffix(cut, " for the station") {
					stations = append(stations, at)
				}
				t.Run(c.Name+"/"+cut, func(t *testing.T) {
					t.Parallel()
					cr := driveCensus(t, c, i, false)
					if len(cr.cuts) != i+1 || cr.cuts[i] != cut {
						t.Fatalf("the drive is not deterministic: walked, cut %d is %q; driven to it, the cuts were %q",
							i, cut, cr.cuts)
					}
					judge(t, cr, cr.cancelled)
					mu.Lock()
					moved[c.Name+"/"+cut] = cr.moved
					if slices.ContainsFunc(cr.bins, (*censusBin).onItsSpot) {
						spared = append(spared, at)
					}
					mu.Unlock()
				})
			}
		}
	})
	t.Run("redirect", func(t *testing.T) {
		for _, at := range stations {
			name := at.c.Name + "/" + at.cut
			if !moved[name] {
				arms["a redirect where no bin had moved: the cancel"]++
				continue
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				cr := driveCensus(t, at.c, at.i, true)
				if len(cr.cuts) <= at.i || cr.cuts[at.i] != at.cut {
					t.Fatalf("the drive is not deterministic: walked, cut %d is %q; driven to it, the cuts were %q",
						at.i, at.cut, cr.cuts)
				}
				judge(t, cr, cr.redirectedHome)
			})
		}
	})
	t.Run("changeover", func(t *testing.T) {
		for _, at := range spared {
			for _, cancel := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/its CANCEL %t", at.c.Name, at.cut, cancel), func(t *testing.T) {
					t.Parallel()
					cr := newCensusRun(t, newPinSim(t, censusDB(t, at.c)), at.c, at.i)
					cr.redirect, cr.act = true, cr.byChangeover(cancel)
					cr.drive()
					judge(t, cr, func() ([]string, []string) {
						if cr.verdict == dispatch.RedirectSent {
							return cr.redirectedHome()
						}
						return cr.cancelled()
					})
				})
			}
		}
	})
	// Each arm of the checks met by at least one bin, or the census no longer
	// has the input to check it.
	for _, arm := range censusArms {
		if arms[arm] == 0 && len(walked) == len(cases)-len(censusNotDriven) {
			t.Errorf("no drive met %q: no case now reaches it, so the census does not check it", arm)
		}
	}
}

// censusArms is every arm of the census's checks, each named as it is counted.
var censusArms = []string{
	"a walk: each bin at its last drop",
	"a cancel: a bin carried, home from the robot's back",
	"a cancel: a bin set down short, home from where it stands",
	"a cancel: the right spare on its kept spot, left",
	"a changeover's cancel: the right spare off its kept spot, home",
	"a redirect: the right spare off its kept spot, home",
	"a cancel: a tool change's set-aside bin back onto the line",
	"a cancel: a bin that had not moved, left",
	"a redirect: a bin carried, home",
	"a redirect: a bin set down short, home",
	"a redirect: a bin that had not moved, left",
	"a redirect where no bin had moved: the cancel",
}

// censusCases is every case the census drives: vectors.json's, then
// legs.json's.
func censusCases(t *testing.T) []comingvectors.Case {
	t.Helper()
	cases, err := comingvectors.Cases()
	testutil.MustNoErr(t, err, "the vectors")
	raw, err := os.ReadFile(censusLegsPath)
	testutil.MustNoErr(t, err, "read legs.json")
	var legs []comingvectors.Case
	testutil.MustNoErr(t, json.Unmarshal(raw, &legs), "decode legs.json")
	return append(cases, legs...)
}

// censusPlace is the place a node is: a store group's slot is its group.
func censusPlace(node string) string {
	for _, g := range []string{censusInbound, censusOutbound} {
		if node == g+"-S1" || node == g+"-S2" {
			return g
		}
	}
	return node
}

// censusHome is the place b goes home to, written out again from the rules
// BinHome goes by, so the census does not ask the code it checks. A bin lifted
// anywhere but the line goes back there. One lifted off the line goes by what
// it is: on quality hold, to the containment its order was taking it to; else
// a consume line's parts to their inbound source, a produce line's finished
// full to the outbound. A tool change's set-aside bin, whose plan puts it back
// on the line, goes back onto it after a cancel; a redirect at a station wait
// sets no bin on the line, so after one it goes by what it is.
func (cr *censusRun) censusHome(b *censusBin) string {
	switch {
	case b.origin != censusLine:
		return censusPlace(b.origin)
	case b.lastDrop == censusLine && !cr.redirect:
		return censusLine
	case strings.HasPrefix(cr.c.Name, "quality hold/"):
		return b.lastDrop
	case censusRole(cr.c) == protocol.ClaimRoleProduce:
		return censusOutbound
	}
	return censusInbound
}

// carried and setDownShort say where the ledger had b at the cut: on the
// robot, or set down on a node that is neither where it stood nor its last
// drop.
func (b *censusBin) carried() bool { return b.atCut == domain.TransitNodeName }

func (b *censusBin) setDownShort() bool {
	return !b.carried() && b.atCut != b.origin && censusPlace(b.atCut) != b.lastDrop
}

// onItsSpot reports that b was set down on the kept spot its fetch names, and
// not lifted off it again, at the cut. Every fetch in the fixture is of the
// right bin.
func (b *censusBin) onItsSpot() bool { return b.setDownShort() && b.atCut == b.spot }

// readAlike is each bin Core's per-bin read at the cut answered other than the
// ledger: carried for a bin on the robot, set down short for one set down
// short, and neither for any other.
func (cr *censusRun) readAlike() []string {
	var bad []string
	for _, b := range cr.bins {
		if (b.trip == domain.TripCarried) != b.carried() || (b.trip == domain.TripSetDownShort) != b.setDownShort() {
			bad = append(bad, fmt.Sprintf("%s: the ledger had it on %s at the cut, and Core's per-bin read said %s",
				b.label, b.atCut, b.trip))
		}
	}
	return bad
}

// walked is the walk to the order's end: delivered, each bin on its last
// drop, no other order. It is the drive's own check: the cuts it names are
// the order's.
func (cr *censusRun) walked() ([]string, []string) {
	var bad, met []string
	if cr.ended.Status != protocol.StatusDelivered {
		bad = append(bad, fmt.Sprintf("the walk ends %s, want delivered", cr.ended.Status))
	}
	bad = append(bad, cr.noOrderOfItsOwn(false)...)
	for _, b := range cr.bins {
		if b.lastDrop != "" && censusPlace(b.end.NodeName) != b.lastDrop {
			bad = append(bad, fmt.Sprintf("%s: the walk leaves it on %s, short of its last drop %s",
				b.label, b.end.NodeName, b.lastDrop))
		}
	}
	if len(bad) == 0 {
		met = append(met, "a walk: each bin at its last drop")
	}
	return bad, met
}

// cancelled is what a station's cancel at the cut leaves: the order
// ends cancelled, each bin carried or set down short is taken home through
// the one door, one recovery order of the cancelled order's from where the
// bin stands (pinned to its robot when it is on one; the fleet picks for a bin
// set down), and stands meanwhile on the robot's back or where it was set
// down; each other bin, and the right spare on its kept spot unless a
// changeover's act made the cancel, is left where it was, held by no order;
// Core makes no order of its own.
func (cr *censusRun) cancelled() ([]string, []string) {
	bad, met := cr.readAlike(), []string(nil)
	if cr.ended.Status != protocol.StatusCancelled {
		bad = append(bad, fmt.Sprintf("the order ends %s, want cancelled", cr.ended.Status))
	}
	bad = append(bad, cr.noOrderOfItsOwn(true)...)
	for _, b := range cr.bins {
		if b.end.AnomalyNote != "" {
			bad = append(bad, b.label+": marked lost")
		}
		var takes []*orders.Order
		for _, x := range cr.others {
			if b.end.ClaimedBy != nil && *b.end.ClaimedBy == x.ID {
				takes = append(takes, x)
			}
		}
		spare := b.onItsSpot()
		if !b.carried() && (!b.setDownShort() || (spare && cr.act == nil)) {
			arm := "a cancel: a bin that had not moved, left"
			if spare {
				arm = "a cancel: the right spare on its kept spot, left"
			}
			if b.end.NodeName != b.atCut || b.end.ClaimedBy != nil {
				bad = append(bad, fmt.Sprintf("%s ends on %s, an order holding it: %t; want it on %s, held by none (%s)",
					b.label, b.end.NodeName, b.end.ClaimedBy != nil, b.atCut, arm))
			} else {
				met = append(met, arm)
			}
			continue
		}
		stands, robot, arm := b.atCut, "", "a cancel: a bin set down short, home from where it stands"
		if b.carried() {
			stands, robot, arm = bins.CarrierNodePrefix+censusRobot, censusRobot, "a cancel: a bin carried, home from the robot's back"
		}
		home := cr.censusHome(b)
		switch {
		case len(takes) != 1:
			bad = append(bad, fmt.Sprintf("%s: %d recovery orders hold it, want one to take it home to %s",
				b.label, len(takes), home))
		case takes[0].SourceNode != stands || censusPlace(takes[0].DeliveryNode) != home || takes[0].RobotID != robot:
			bad = append(bad, fmt.Sprintf("%s: its recovery goes %s->%s on robot %q, want %s->%s on %q",
				b.label, takes[0].SourceNode, takes[0].DeliveryNode, takes[0].RobotID, stands, home, robot))
		case b.end.NodeName != stands:
			bad = append(bad, fmt.Sprintf("%s: recorded on %s while its recovery is due, want %s", b.label, b.end.NodeName, stands))
		default:
			met = append(met, arm)
			if spare {
				met = append(met, "a changeover's cancel: the right spare off its kept spot, home")
			}
			if home == censusLine {
				met = append(met, "a cancel: a tool change's set-aside bin back onto the line")
			}
		}
	}
	return bad, met
}

// redirectedHome is what a redirect leaves at a station wait where a
// bin had moved (every home in the fixture has room): it is sent, its bin rows
// match its steps, its new rest sets no bin on the line, and the order ends
// confirmed by Core with each bin that had moved home and each other bin left
// where it was, held by no order, and no other order made.
func (cr *censusRun) redirectedHome() ([]string, []string) {
	bad, met := cr.readAlike(), []string(nil)
	if cr.verdict != dispatch.RedirectSent {
		return append(bad, "the redirect was not sent: "+cr.redirected), nil
	}
	if !strings.Contains(cr.redirected, censusRowsMatched) {
		bad = append(bad, "after the redirect "+cr.redirected)
	}
	for _, s := range cr.onLine {
		bad = append(bad, "the new rest sets a bin on the line: "+s)
	}
	if cr.ended.Status != protocol.StatusConfirmed {
		bad = append(bad, fmt.Sprintf("the order ends %s, want confirmed by Core", cr.ended.Status))
	}
	bad = append(bad, cr.noOrderOfItsOwn(false)...)
	for _, b := range cr.bins {
		got, want, arm := b.end.NodeName, b.atCut, "a redirect: a bin that had not moved, left"
		switch {
		case b.carried():
			got, want, arm = censusPlace(got), cr.censusHome(b), "a redirect: a bin carried, home"
		case b.setDownShort():
			got, want, arm = censusPlace(got), cr.censusHome(b), "a redirect: a bin set down short, home"
		}
		if got != want || b.end.ClaimedBy != nil || b.end.AnomalyNote != "" {
			bad = append(bad, fmt.Sprintf("%s (on %s at the cut) ends on %s held by order %v, want on %s held by none",
				b.label, b.atCut, b.end.NodeName, b.end.ClaimedBy, want))
			continue
		}
		met = append(met, arm)
		if b.onItsSpot() {
			met = append(met, "a redirect: the right spare off its kept spot, home")
		}
	}
	return bad, met
}

// noOrderOfItsOwn is every order Core made that is not a recovery of the
// order's (none at all unless recoveries is set): a path of the builder's own.
func (cr *censusRun) noOrderOfItsOwn(recoveries bool) []string {
	var bad []string
	for _, x := range cr.others {
		if !recoveries || x.RecoversOrderID == nil || *x.RecoversOrderID != cr.ended.ID {
			bad = append(bad, fmt.Sprintf("Core made order %d, %s %s->%s, of its own", x.ID, x.OrderType,
				x.SourceNode, x.DeliveryNode))
		}
	}
	return bad
}

// driveCensus drives c on a database (censusDB) and an engine of its own,
// cancelling at cut cutAt (-1: walk it to its end), or redirecting there.
func driveCensus(t *testing.T, c comingvectors.Case, cutAt int, redirect bool) *censusRun {
	t.Helper()
	cr := newCensusRun(t, newPinSim(t, censusDB(t, c)), c, cutAt)
	cr.redirect = redirect
	cr.drive()
	return cr
}

// censusDB is a database of t's own holding c's nodes (censusNodes), cloned
// from a template every drive whose case stands the same nodes shares. The
// bins, the claims and the orders are each drive's own: a drive writes them,
// and Core's sweeps and the drive's record read every row it holds.
func censusDB(t *testing.T, c comingvectors.Case) *store.DB {
	t.Helper()
	names := censusNodeNames(censusSteps(t, c))
	db, _ := testdb.OpenSeeded(t, testdb.Seed{Key: "cancel census nodes: " + strings.Join(names, " "),
		Write: func(db *store.DB) error {
			censusNodes(t, db, names)
			return nil
		}})
	return db
}

// censusNodeNames is every node a case stands: the process's six, then each
// other node its steps name, in step order.
func censusNodeNames(steps []protocol.ComplexOrderStep) []string {
	names := []string{"LINE", "B", "IN", "IN-STG", "OUT-STG", "OUT"}
	for _, s := range steps {
		if s.Node != "" && !slices.Contains(names, s.Node) {
			names = append(names, s.Node)
		}
	}
	return names
}

// censusNodes writes the bin type, the parts and the nodes named, in order. IN
// and OUT are store groups of two slots; every other node is a single
// position.
func censusNodes(t *testing.T, db *store.DB, names []string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO bin_types (code, description) VALUES ('DEFAULT', 'Default test bin type')
		ON CONFLICT (code) DO NOTHING`); err != nil {
		t.Fatalf("ensure default bin type: %v", err)
	}
	for _, code := range []string{"PART", "NEXT"} {
		testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: code, Description: "census part", UOPCapacity: 10}), "payload "+code)
	}
	for _, name := range names {
		switch name {
		case "IN", "OUT":
			censusGroup(t, db, name)
		default:
			pinNode(t, db, name)
		}
	}
}

// newCensusRun stands c's bins and claims on the rig, whose database holds c's
// nodes (censusDB), and sends its order, to be driven to cut cutAt.
func newCensusRun(t *testing.T, rig *pinRig, c comingvectors.Case, cutAt int) *censusRun {
	t.Helper()
	cr := &censusRun{pinRig: rig, c: c, uuid: "cc-order", cutAt: cutAt}
	cr.robot = fleet.RobotStatus{VehicleID: censusRobot, Connected: true, Available: true, JackState: 3}
	steps := censusSteps(t, c)
	cr.fixtures(steps)
	cr.create(steps)
	return cr
}

func censusSteps(t *testing.T, c comingvectors.Case) []protocol.ComplexOrderStep {
	t.Helper()
	var steps []protocol.ComplexOrderStep
	if len(c.Steps) > 0 {
		testutil.MustNoErr(t, json.Unmarshal(c.Steps, &steps), c.Name)
	}
	return steps
}

// censusRole is the case's claim role, read off its name.
func censusRole(c comingvectors.Case) protocol.ClaimRole {
	if strings.Contains(c.Name, "/produce/") {
		return protocol.ClaimRoleProduce
	}
	return protocol.ClaimRoleConsume
}

// fixtures stands the case's bins and the process's claims on the nodes its
// database holds (censusDB). A pickup finds a bin where it lifts (an empty
// where the step asks for one, else a full of the step's part, PART when it
// names none), except at a single position the order set a bin down on first.
// The claims name IN the inbound source of PART and NEXT and OUT the outbound
// destination, so the cancel return has a declared place. They come after the
// bins: their replace places each bin it finds on a node the process newly
// claims (plantclaims.ReplaceProcessFromStation).
func (cr *censusRun) fixtures(steps []protocol.ComplexOrderStep) {
	t, db := cr.t, cr.db
	t.Helper()
	// A bin wherever the order lifts one it did not set down first; in a group
	// (IN, OUT) whatever it set down there, which takes the other slot.
	setDown := map[string]bool{}
	stood := map[string]bool{}
	for _, s := range steps {
		switch s.Action {
		case protocol.ActionDropoff:
			setDown[s.Node] = true
		case protocol.ActionPickup:
			group := s.Node == "IN" || s.Node == "OUT"
			if s.Node == "" || (setDown[s.Node] && !group) || stood[s.Node] {
				continue
			}
			stood[s.Node] = true
			cr.standBin(cr.node(s.Node), s.Empty, s.PayloadCode)
		}
	}
	cr.plainFixtures()
	// A station's quality-hold move holds its bin from the order's issue
	// (dispatch.Need.QualityHoldBy); the legs file says so only by the name.
	if strings.HasPrefix(cr.c.Name, "quality hold/") {
		_, err := db.Exec(`UPDATE bins SET quality_hold = true WHERE node_id = $1`, cr.node("LINE").ID)
		testutil.MustNoErr(t, err, "hold the line's bin")
	}
	role := censusRole(cr.c)
	claim := func(style, payload string) plantclaims.ClaimRow {
		return plantclaims.ClaimRow{ProcessID: "PROC-CC", StyleID: style, CoreNodeName: censusLine, Role: role,
			SwapMode: protocol.SwapModeSimple, PayloadCode: payload, InboundSource: censusInbound,
			OutboundDestination: censusOutbound}
	}
	testutil.MustNoErr(t, db.ReplacePlantClaims("PROC-CC",
		[]plantclaims.StyleRow{{ProcessID: "PROC-CC", StyleID: "STY-A", ConfigGen: 1, IsActive: true},
			{ProcessID: "PROC-CC", StyleID: "STY-B", ConfigGen: 1}},
		[]plantclaims.ClaimRow{claim("STY-A", "PART"), claim("STY-B", "NEXT")}, 0), "the process's claims")
}

// plainFixtures stands the bin a plain order lifts: a retrieve's at IN, a
// move's on the on-deck B, a store's on the line.
func (cr *censusRun) plainFixtures() {
	switch protocol.OrderType(cr.c.OrderType) {
	case protocol.OrderTypeRetrieve:
		if len(cr.c.Steps) == 0 {
			cr.standBin(cr.node("IN"), false, "")
		}
	case protocol.OrderTypeRetrieveEmpty:
		cr.standBin(cr.node("IN"), true, "")
	case protocol.OrderTypeMove:
		cr.standBin(cr.node("B"), false, "")
	case protocol.OrderTypeStore:
		cr.standBin(cr.node("LINE"), false, "")
	}
}

// node is the drive's node named name.
func (cr *censusRun) node(name string) *nodes.Node {
	cr.t.Helper()
	n, err := cr.db.GetNodeByName(name)
	testutil.MustNoErr(cr.t, err, "node "+name)
	return n
}

// censusLabels names a bin by where it stands at the start.
var censusLabels = map[string]string{"LINE": "OLD", "B": "BACK", "IN": "FRESH", "SPOT": "SPARE"}

// standBin stands one bin at n (in a group, in its first slot): an empty, or
// a full of payload (PART when "").
func (cr *censusRun) standBin(n *nodes.Node, empty bool, payload string) {
	t, db := cr.t, cr.db
	t.Helper()
	at := n
	if n.NodeTypeCode == protocol.NodeClassNGRP || n.IsSynthetic {
		slot, err := db.GetNodeByName(n.Name + "-S1")
		testutil.MustNoErr(t, err, "slot of "+n.Name)
		at = slot
	}
	label, ok := censusLabels[n.Name]
	if !ok {
		label = "BIN-" + n.Name
	}
	bt, err := db.GetBinTypeByCode("DEFAULT")
	testutil.MustNoErr(t, err, "bin type")
	cr.bins = append(cr.bins, &censusBin{label: label, origin: at.Name})
	if empty {
		b := &bins.Bin{BinTypeID: bt.ID, Label: "CC-" + label, NodeID: &at.ID, Status: "available"}
		testutil.MustNoErr(t, db.CreateBin(b), "bin "+label)
		cr.cart(label, b)
		return
	}
	if payload == "" {
		payload = "PART"
	}
	cr.cart(label, confirmedCart(t, db, payload, at.ID, bt.ID, "CC-"+label, 5))
}

// censusGroup writes a store group of two flat slots, name-S1 and name-S2.
func censusGroup(t *testing.T, db *store.DB, name string) {
	t.Helper()
	ngrp, err := db.GetNodeTypeByCode(protocol.NodeClassNGRP)
	testutil.MustNoErr(t, err, "NGRP type")
	stor := storNodeType(t, db)
	grp := &nodes.Node{Name: name, NodeTypeID: &ngrp.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "group "+name)
	for _, s := range []string{"-S1", "-S2"} {
		slot := &nodes.Node{Name: name + s, NodeTypeID: &stor.ID, ParentID: &grp.ID, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(slot), "slot "+name+s)
	}
}

// create sends the case's order as the Edge does.
func (cr *censusRun) create(steps []protocol.ComplexOrderStep) {
	d := cr.eng.Dispatcher()
	env := testEnvelope()
	switch typ := protocol.OrderType(cr.c.OrderType); typ {
	case protocol.OrderTypeComplex:
		d.HandleComplexOrderRequest(env, &protocol.ComplexOrderRequest{OrderUUID: cr.uuid, PayloadCode: "PART",
			Quantity: 1, ProcessNode: "LINE", Steps: steps})
	default:
		req := &protocol.OrderRequest{OrderUUID: cr.uuid, OrderType: typ, Quantity: 1,
			DeliveryNode: cr.c.DeliveryNode, ProcessNode: "LINE"}
		switch typ {
		case protocol.OrderTypeRetrieve:
			req.PayloadCode = "PART"
			if len(steps) > 0 {
				req.SourceNode = steps[0].Node
			}
		case protocol.OrderTypeRetrieveEmpty:
			req.OrderType, req.RetrieveEmpty = protocol.OrderTypeRetrieve, true
		case protocol.OrderTypeMove:
			req.SourceNode, req.PayloadCode = "B", "PART"
		case protocol.OrderTypeStore:
			req.SourceNode, req.PayloadCode = "LINE", "PART"
		}
		d.HandleOrderRequest(env, req)
	}
	cr.trackUUID("order", cr.uuid)
}

// cut is one point a robot can stand on the order: the drive cancels here when
// it is the cut asked for.
func (cr *censusRun) cut(name string) bool {
	i := len(cr.cuts)
	cr.cuts = append(cr.cuts, fmt.Sprintf("%02d %s", i+1, name))
	if i != cr.cutAt {
		return false
	}
	o, err := cr.db.GetOrderByUUID(cr.uuid)
	testutil.MustNoErr(cr.t, err, "read the order")
	trips, err := cr.db.OrderTrips([]*orders.Order{o})
	testutil.MustNoErr(cr.t, err, "the order's trip")
	cr.trip = trips[o.ID].String()
	carts, err := cr.db.OrderCartTrips([]*orders.Order{o})
	testutil.MustNoErr(cr.t, err, "each bin's trip")
	cr.readPlan(o)
	var each []string
	for i, c := range cr.carts {
		b, err := cr.db.GetBin(c.id)
		testutil.MustNoErr(cr.t, err, "read "+c.label)
		cr.bins[i].atCut = b.NodeName
		for _, ct := range carts[o.ID] {
			if ct.BinID == c.id {
				each = append(each, c.label+" "+ct.Trip.String())
				cr.bins[i].trip = ct.Trip
				cr.moved = cr.moved || ct.Trip == domain.TripCarried || ct.Trip == domain.TripSetDownShort
			}
		}
	}
	if len(each) > 0 {
		cr.trip += "; " + strings.Join(each, ", ")
	}
	if cr.at != nil {
		return cr.at(cr.cuts[i])
	}
	if cr.redirect {
		return cr.redirectAndRecord()
	}
	cr.cancelAndRecord()
	return true
}

// readPlan sets each bin's last drop (domain.StepNode of the last drop step its
// rows name) and the kept spot its pickup names, from o's plan.
func (cr *censusRun) readPlan(o *orders.Order) {
	var steps []plan.Step
	if o.StepsJSON != "" {
		testutil.MustNoErr(cr.t, json.Unmarshal([]byte(o.StepsJSON), &steps), "decode the plan")
	}
	for i, c := range cr.carts {
		last := -1
		for _, row := range o.Carts {
			if row.BinID == c.id && row.PickStep != nil && *row.PickStep >= 0 && *row.PickStep < len(steps) {
				cr.bins[i].spot = cmp.Or(steps[*row.PickStep].SpareNode, cr.bins[i].spot)
			}
			if row.BinID == c.id && row.DropStep != nil && *row.DropStep > last {
				last = *row.DropStep
			}
		}
		cr.bins[i].lastDrop = censusPlace(domain.StepNode(o, last))
	}
}

// report puts the robot in the engine's cache as the fleet would report it,
// and runs the watch the robot poll runs on a change.
func (cr *censusRun) report() {
	cr.robot.IsLoaded, cr.robot.JackIsFull = cr.carrying > 0, cr.carrying > 0
	if cr.carrying > 0 {
		cr.robot.JackState, cr.robot.LiftHeight = 1, 0.0601
	} else {
		cr.robot.JackState, cr.robot.LiftHeight = 3, 0
	}
	cacheRobot(cr.eng, cr.robot)
	cr.eng.sweepCarriedBins()
	cr.eng.after.settle()
}

func (cr *censusRun) drive() {
	// No cut before the robot has done anything: a cancel there should read
	// alike in every case (cancelled, nothing lifted, no other order), so it
	// is not driven.
	po := cr.order("order")
	if po.vid == "" {
		cr.row = "never reached the fleet: " + cr.record()
		return
	}
	cr.robot.Busy, cr.robot.Available = true, false
	cr.sim.DriveStateWithRobot(po.vid, "RUNNING", censusRobot)
	cr.report()
	cr.sync()
	for {
		for po.done < po.sent {
			blocks := cr.sim.BlocksForOrder(po.vid)
			b := blocks[po.done]
			cr.finish("order")
			cr.robot.CurrentStation, cr.robot.LastStation = b.Location, b.Location
			switch b.BinTask {
			case "JackLoad":
				cr.carrying++
			case "JackUnload":
				cr.carrying--
			}
			cr.report()
			ov := cr.sim.GetOrder(po.vid)
			last := ov != nil && ov.Complete && po.done == len(cr.sim.BlocksForOrder(po.vid))
			var name string
			switch b.BinTask {
			case "JackLoad":
				name = "carrying, lifted at " + b.Location
			case "JackUnload":
				if !last {
					name = "set down at " + b.Location + ", short of the last drop"
				}
			}
			if name != "" && cr.cut(name) {
				return
			}
		}
		ov := cr.sim.GetOrder(po.vid)
		if ov == nil || ov.Complete {
			break
		}
		at := ""
		if po.done > 0 {
			at = cr.sim.BlocksForOrder(po.vid)[po.done-1].Location
		}
		sent := po.sent
		cr.sim.DriveStateWithRobot(po.vid, "RUNNING", censusRobot)
		cr.sim.DriveStateWithRobot(po.vid, "WAITING", censusRobot)
		cr.sync()
		if po.sent > sent {
			if cr.cut("at Core's wait at " + at) {
				return
			}
			continue
		}
		if cr.cut("waiting at " + at + " for the station") {
			return
		}
		if cr.redirected == "" {
			cr.eng.Dispatcher().HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{OrderUUID: cr.uuid})
			cr.sync()
		}
		if po.sent == sent {
			cr.row = "released and nothing appended: " + cr.record()
			return
		}
	}
	cr.sim.DriveStateWithRobot(po.vid, "RUNNING", censusRobot)
	cr.sim.DriveStateWithRobot(po.vid, "FINISHED", censusRobot)
	cr.eng.after.settle()
	cr.robot.Busy, cr.robot.Available = false, true
	cr.report()
	cr.sync()
	cr.row = cr.record()
}

// cancelAndRecord is the station's cancel, then what Core does after it, then
// the row.
func (cr *censusRun) cancelAndRecord() {
	cr.eng.Dispatcher().HandleOrderCancel(testEnvelope(), &protocol.OrderCancel{OrderUUID: cr.uuid,
		Reason: "census", Intent: true})
	cr.afterStop()
}

// byChangeover is a changeover's act on the order, a START's or its CANCEL's
// (dispatch.Dispatcher.ChangeoverOrders), as the redirect's answer: sent, or
// cancelled.
func (cr *censusRun) byChangeover(cancel bool) func(int64) (dispatch.RedirectVerdict, string) {
	return func(orderID int64) (dispatch.RedirectVerdict, string) {
		ask := protocol.ChangeoverAsk{Process: "PROC-CC", Changeover: 1, Origin: "7b0f3c1e-52a4-4c1d-9a53-0d3e6b8f2a10",
			OnlyOrigin: cancel, Nodes: []string{censusLine, "SPOT"}}
		if cancel {
			_, err := cr.db.Exec(`UPDATE orders SET origin_id=$1 WHERE id=$2`, ask.Origin, orderID)
			testutil.MustNoErr(cr.t, err, "the changeover's own order")
		}
		did, err := cr.eng.Dispatcher().ChangeoverOrders("line-1", ask, true)
		testutil.MustNoErr(cr.t, err, "the changeover's act")
		if len(did) != 1 {
			cr.t.Fatalf("the act picked %+v, want the one order", did)
		}
		if did[0].Verdict == protocol.ChangeoverRedirect {
			return dispatch.RedirectSent, did[0].Why
		}
		return dispatch.RedirectCancelled, did[0].Why
	}
}

// redirectAndRecord is the redirect home in place of the station's cancel
// (dispatch.Dispatcher.RedirectHome, or act), with whether the order's bin rows match
// its steps after it (censusRowsMatch) and each step of the new rest that sets
// a bin on the line. Sent, the drive goes on to the order's end, where the row
// is taken (false); otherwise what Core does after it, then the row.
func (cr *censusRun) redirectAndRecord() bool {
	o, err := cr.db.GetOrderByUUID(cr.uuid)
	testutil.MustNoErr(cr.t, err, "read the order")
	act := cr.act
	if act == nil {
		act = func(id int64) (dispatch.RedirectVerdict, string) {
			return cr.eng.Dispatcher().RedirectHome(id, dispatch.CancelCause{Code: protocol.TermOperatorCancelled, Actor: "census"})
		}
	}
	v, why := act(o.ID)
	o, err = cr.db.GetOrderByUUID(cr.uuid)
	testutil.MustNoErr(cr.t, err, "read the order")
	cr.verdict = v
	cr.redirected = "redirect " + string(v) + ", " + censusRowsMatch(o)
	var steps []plan.Step
	testutil.MustNoErr(cr.t, json.Unmarshal([]byte(o.StepsJSON), &steps), "decode the plan")
	rest := false
	for i, s := range steps {
		if rest && s.Action == protocol.ActionDropoff && (s.Node == censusLine || s.Group == censusLine) {
			cr.onLine = append(cr.onLine, fmt.Sprintf("step %d, %s at %s", i, s.Action, censusLine))
		}
		rest = rest || s.Redirect != nil
	}
	if v == dispatch.RedirectSent {
		cr.sync()
		return false
	}
	cr.redirected += " (" + why + ")"
	cr.afterStop()
	return true
}

// censusRowsMatch says whether each of the order's bin rows names steps of its
// plan that do what the row says: its lift a pickup, its set-down a dropoff.
func censusRowsMatch(o *orders.Order) string {
	var steps []protocol.ComplexOrderStep
	if json.Unmarshal([]byte(o.StepsJSON), &steps) != nil {
		return "its steps do not read"
	}
	is := func(at *int, action string) bool {
		return at == nil || (action == protocol.ActionPickup && *at == domain.InHand) ||
			(*at >= 0 && *at < len(steps) && steps[*at].Action == action)
	}
	for _, c := range o.Carts {
		if !is(c.PickStep, protocol.ActionPickup) || !is(c.DropStep, protocol.ActionDropoff) {
			return fmt.Sprintf("a row of bin %d does not match its steps", c.BinID)
		}
	}
	return censusRowsMatched
}

// censusRowsMatched is censusRowsMatch's answer when every row matches.
const censusRowsMatched = "rows match its steps"

// afterStop is what Core does once the order's job is stopped, then the row.
func (cr *censusRun) afterStop() {
	cr.eng.after.settle()
	// The fleet has stopped the job: the robot stands where it was, at rest.
	cr.robot.Busy, cr.robot.Available = false, true
	cr.report()
	cr.eng.sweepStrandedBins()
	cr.eng.after.settle()
	cr.report()
	cr.sync()
	cr.row = cr.record()
}

// record keeps the order, each bin's row and every other order Core holds
// (on a walk, with each bin's last drop as delivered), and is the drive's row
// for a message: the order's status (after a cut, with what Core answered to
// where its bin was when the cancel came), each bin where it is recorded (its
// holder in brackets, "lost" when it is marked an anomaly), the other orders.
func (cr *censusRun) record() string {
	t := cr.t
	o, err := cr.db.GetOrderByUUID(cr.uuid)
	testutil.MustNoErr(t, err, "read the order")
	cr.ended = o
	if cr.cutAt < 0 {
		cr.readPlan(o)
	}
	parts := []string{string(o.Status)}
	if cr.trip != "" {
		parts[0] += " (asked: " + cr.trip + ")"
	}
	var where []string
	for i, c := range cr.carts {
		b, err := cr.db.GetBin(c.id)
		testutil.MustNoErr(t, err, "read "+c.label)
		cr.bins[i].end = *b
		s := c.label + "@" + b.NodeName
		if b.ClaimedBy != nil {
			holder := "order"
			if *b.ClaimedBy != o.ID {
				holder = fmt.Sprintf("other %d", *b.ClaimedBy)
				if other, err := cr.db.GetOrder(*b.ClaimedBy); err == nil && other != nil {
					holder = string(other.OrderType)
				}
			}
			s += "[" + holder + "]"
		}
		if b.AnomalyNote != "" {
			s += "(lost)"
		}
		where = append(where, s)
	}
	parts = append(parts, strings.Join(where, " "))
	all, err := cr.db.ListOrders("", 50)
	testutil.MustNoErr(t, err, "list orders")
	var others []string
	cr.others = nil
	for _, x := range all {
		if x.ID == o.ID {
			continue
		}
		cr.others = append(cr.others, x)
		s := fmt.Sprintf("%s %s->%s %s", x.OrderType, x.SourceNode, x.DeliveryNode, x.Status)
		if x.RecoversOrderID != nil && *x.RecoversOrderID == o.ID {
			s += " recovers it"
		}
		if x.RobotID != "" {
			s += " on " + x.RobotID
		}
		others = append(others, s)
	}
	sort.Strings(others)
	if len(others) == 0 {
		others = []string{"no other order"}
	}
	parts = append(parts, strings.Join(others, "; "))
	if cr.redirected != "" {
		parts = append([]string{cr.redirected}, parts...)
	}
	return strings.Join(parts, " | ")
}
