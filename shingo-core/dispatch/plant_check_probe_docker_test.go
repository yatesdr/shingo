//go:build docker && probe

package dispatch

// plant_check_probe_docker_test.go: THE CORE-SIDE PLANT CHECK. Never run by
// the gate (the probe tag): a lane runs it per step, through the script that
// names the plant files and compares each pair against a baseline
// (work folder, gate-fast/lanes-B/m-core8a/run-core-plant-check.sh). It reads
// the plant files at run time; nothing from a plant is in this file or in the
// tree, and its output goes where PLANTCHECK_OUT says, outside the tree.
//
// Why it exists: the Edge's plant replays build every plan a plant's claims
// make and run no line of Core, so a Core step can move a plant's dispatch and
// every replay stays green. This sends each Edge-built pair through Core's
// intake and dispatcher, in a docker world built from a plant's Core node tree.
//
// What it reads:
//   - PLANTCHECK_NODES: the plant's node tree (*-nodes.txt: every node, its
//     group, every loader position with its loader, layout, kind and pin);
//   - PLANTCHECK_LOADERS: a Core pull's "loader|" rows, for each loader's role
//     and its fed/pulled-directly flags;
//   - PLANTCHECK_NORMAL and/or PLANTCHECK_CHANGEOVER: the replays' output, the
//     normal swaps' order.complex_request JSON and the changeover pairs'
//     bracketed steps.
//
// One world per pair, in its own cloned database: the plant's tree, its
// loaders and pins, and one bin on every node a leg lifts from. Two switches:
//   - PLANTCHECK_GROUPED=1 also stands each dedicated loader's parentless
//     positions in a plain node group of its own (the grouped world);
//     PLANTCHECK_GROUPED=saved instead saves every loader once through the
//     loaders page's door (service.LoaderService.Update), which since step 6
//     makes each loader's group from its free positions and leaves one in a
//     plant's group where it is: "a loader saved after the upgrade". Its rows
//     are compared with the grouped world's (the group's name aside, they are
//     the same world: a dedicated loader's parentless positions in a group of
//     its own, every multi-window loader's windows left in the plant's
//     groups);
//   - PLANTCHECK_SEED=fifo also fills every buffer of a dedicated loader whose
//     home a full-carrying leg lifts from, the first with an older partial of
//     that part (FIFO takes it ahead of the home's bin), so a return whose home
//     its sibling does not empty finds no free buffer and reaches the park's
//     vacated arm (placeVacated).
//
// Each pair's outcome is one line of PLANTCHECK_OUT, sorted: each leg sent or
// its status and cause, then every pickup and drop of its plan after the pass
// with its node, a vacate-stamped drop marked. PLANTCHECK_PASSES runs more than
// one pass (default 1). PLANTCHECK_DEBUG=1 logs the dispatcher's finder, queue
// and park lines per pair.
//
// Its limits: one bin per lifted node; the changeover's bracket form (every
// wait a station wait, a drop followed by a wait at its node the exclusive
// staging); the legs submitted in the replay's order.
//
// Two measurements ride the same tag, at the end of this file:
// TestPlantCheck_PairPassStatements (statements per whole pass of a two-robot
// pair) and TestPlantCheck_NPass (whether a pair leaves over several passes,
// either creation order).

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/parkvectors"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

type plantNode struct {
	name, typ, parent, loader, layout, kind, pin string
}

func readPlantNodes(t *testing.T, path string) []plantNode {
	t.Helper()
	f, err := os.Open(path)
	testutil.MustNoErr(t, err, "open "+path)
	defer f.Close()
	var out []plantNode
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := sc.Text()
		if strings.HasPrefix(l, "#") || !strings.Contains(l, "|") {
			continue
		}
		c := strings.Split(l, "|")
		if len(c) < 9 || c[0] == "" || c[0][0] < '0' || c[0][0] > '9' {
			continue
		}
		n := plantNode{name: c[1], typ: c[2]}
		if c[5] != "-" {
			n.parent = c[5]
		}
		if c[8] != "-" {
			lp := strings.SplitN(c[8], "/", 4)
			for len(lp) < 4 {
				lp = append(lp, "")
			}
			n.loader, n.layout, n.kind, n.pin = lp[0], lp[1], lp[2], lp[3]
		}
		out = append(out, n)
	}
	return out
}

type plantPair struct {
	key   string
	plans [2]protocol.ComplexOrderRequest
}

var (
	plantStepRe     = regexp.MustCompile(`^(wait|pickup|dropoff)@`)
	plantNextStepRe = regexp.MustCompile(` (wait|pickup|dropoff)@`)
	plantSupplyRe   = regexp.MustCompile(`supply=\[(.*?)\] evac=\[(.*?)\] next=`)
)

// parseBracket turns the changeover replay's "[wait@X pickup@X dropoff@Y]"
// into steps: a wait is a station wait, a dropoff followed by a wait at the
// same node is the exclusive staging drop.
func parseBracket(s string) []protocol.ComplexOrderStep {
	var steps []protocol.ComplexOrderStep
	rest := strings.TrimSpace(s)
	for rest != "" {
		m := plantStepRe.FindStringIndex(rest)
		if m == nil {
			break
		}
		next := plantNextStepRe.FindStringIndex(rest[m[1]:])
		tok := rest
		if next != nil {
			tok = rest[:m[1]+next[0]]
			rest = rest[m[1]+next[0]+1:]
		} else {
			rest = ""
		}
		at := strings.Index(tok, "@")
		action, node := tok[:at], tok[at+1:]
		st := protocol.ComplexOrderStep{Action: action}
		if i := strings.Index(node, "{"); i >= 0 && strings.HasSuffix(node, "}") {
			st.PayloadCode = node[i+1 : len(node)-1]
			node = node[:i]
		}
		if strings.HasSuffix(node, "+empty") {
			st.Empty = true
			node = strings.TrimSuffix(node, "+empty")
		}
		st.Node = node
		if action == protocol.ActionWait {
			st.WaitKind = "station"
		}
		steps = append(steps, st)
	}
	for i := 0; i+1 < len(steps); i++ {
		if steps[i].Action == protocol.ActionDropoff && steps[i+1].Action == protocol.ActionWait && steps[i+1].Node == steps[i].Node {
			steps[i].ExclusiveSlot = true
		}
	}
	return steps
}

// readPlantPairs reads the plant's pairs: each normal swap by its claim, line,
// mode and spare state; each distinct changeover pair of plans once, keyed by
// the first process, style change and line that made it.
func readPlantPairs(t *testing.T, plant, normalPath, changeoverPath string) []plantPair {
	t.Helper()
	var out []plantPair
	if normalPath != "" {
		f, err := os.Open(normalPath)
		testutil.MustNoErr(t, err, "open "+normalPath)
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		for sc.Scan() {
			c := strings.Split(sc.Text(), "\t")
			if len(c) < 6 || c[0] != plant {
				continue
			}
			var reqs []protocol.ComplexOrderRequest
			txt := c[5]
			for {
				j := strings.Index(txt, `{"order_uuid"`)
				if j < 0 {
					break
				}
				dec := json.NewDecoder(strings.NewReader(txt[j:]))
				var r protocol.ComplexOrderRequest
				if err := dec.Decode(&r); err != nil {
					t.Fatalf("%s: %v", c[1], err)
				}
				reqs = append(reqs, r)
				txt = txt[j+int(dec.InputOffset()):]
			}
			if len(reqs) == 2 {
				key := strings.Join([]string{"normal", c[1], c[2], c[3], c[4]}, " ")
				out = append(out, plantPair{key: key, plans: [2]protocol.ComplexOrderRequest{reqs[0], reqs[1]}})
			}
		}
	}
	if changeoverPath != "" {
		f, err := os.Open(changeoverPath)
		testutil.MustNoErr(t, err, "open "+changeoverPath)
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		seen := map[string]bool{}
		for sc.Scan() {
			c := strings.Split(sc.Text(), "\t")
			if len(c) < 5 || c[0] != plant {
				continue
			}
			for _, part := range strings.Split(c[4], " | ") {
				m := plantSupplyRe.FindStringSubmatch(part)
				if m == nil {
					continue
				}
				// one world per distinct pair of plans: identical node entries across
				// style pairs plan the same legs
				sig := m[1] + "||" + m[2]
				if seen[sig] {
					continue
				}
				seen[sig] = true
				line := strings.SplitN(part, " ", 2)[0]
				a := protocol.ComplexOrderRequest{OrderUUID: "A", ProcessNode: line, Quantity: 1, SiblingOrderUUID: "B",
					Steps: parseBracket(m[1])}
				b := protocol.ComplexOrderRequest{OrderUUID: "B", ProcessNode: line, Quantity: 1, SiblingOrderUUID: "A",
					Steps: parseBracket(m[2])}
				key := strings.Join([]string{"changeover", c[1], c[2], line}, " ")
				out = append(out, plantPair{key: key, plans: [2]protocol.ComplexOrderRequest{a, b}})
			}
		}
	}
	return out
}

// plantLoaderFact is a loader's role and direct flags, from a Core pull's
// "loader|" rows (PLANTCHECK_LOADERS), keyed by name and layout.
type plantLoaderFact struct {
	role        string
	fed, pulled bool
}

func readPlantLoaders(t *testing.T, path string) map[string]plantLoaderFact {
	t.Helper()
	out := map[string]plantLoaderFact{}
	if path == "" {
		return out
	}
	f, err := os.Open(path)
	testutil.MustNoErr(t, err, "open "+path)
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		c := strings.Split(sc.Text(), "|")
		if len(c) < 13 || c[0] != "loader" {
			continue
		}
		k := c[2] + "/" + c[4]
		if _, ok := out[k]; !ok {
			out[k] = plantLoaderFact{role: c[3], fed: c[11] == "t", pulled: c[12] == "t"}
		}
	}
	return out
}

// plantCheck is one run's plant: its tree and its loaders' facts.
type plantCheck struct {
	tree    []plantNode
	loaders map[string]plantLoaderFact
}

func (pc *plantCheck) fact(n plantNode) plantLoaderFact {
	if lf, ok := pc.loaders[n.loader+"/"+n.layout]; ok {
		return lf
	}
	return plantLoaderFact{role: "produce"}
}

// world builds the plant's node tree, loaders and pins in db.
func (pc *plantCheck) world(t *testing.T, db *store.DB, grouped bool) map[string]*nodes.Node {
	t.Helper()
	testdb.SetupTestData(t, db)
	byName := map[string]*nodes.Node{}
	for _, n := range pc.tree {
		if n.typ == protocol.NodeClassNGRP {
			id, err := db.CreateNodeGroup(n.name)
			testutil.MustNoErr(t, err, "group "+n.name)
			g, err := db.GetNode(id)
			testutil.MustNoErr(t, err, "read group "+n.name)
			byName[n.name] = g
		}
	}
	for _, n := range pc.tree {
		if _, ok := byName[n.name]; ok {
			continue
		}
		if have, err := db.GetNodeByDotName(n.name); err == nil && have != nil {
			byName[n.name] = have // a node every database has (_TRANSIT)
			continue
		}
		nn := &nodes.Node{Name: n.name, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(nn), "node "+n.name)
		byName[n.name] = nn
	}
	for _, n := range pc.tree {
		if n.parent == "" {
			continue
		}
		p, ok := byName[n.parent]
		if !ok {
			continue
		}
		testutil.MustNoErr(t, db.ReparentNode(byName[n.name].ID, &p.ID, 0), "reparent "+n.name)
	}
	loaderIDs := map[string]int64{}
	for _, n := range pc.tree {
		if n.loader == "" {
			continue
		}
		id, ok := loaderIDs[n.loader]
		if !ok {
			var err error
			lf := pc.fact(n)
			id, err = db.CreateLoader(store.Loader{Name: n.loader, Role: lf.role, Layout: n.layout, Replenishment: "operator",
				FedDirectly: lf.fed, PulledDirectly: lf.pulled})
			testutil.MustNoErr(t, err, "loader "+n.loader)
			loaderIDs[n.loader] = id
		}
		plantPayload(t, db, n.pin)
		kind := loaders.HomeKindHome
		if n.kind == "buffer" {
			kind = loaders.HomeKindBuffer
		}
		testutil.MustNoErr(t, db.UpsertLoaderHome(store.LoaderHome{LoaderID: id, PositionNodeID: byName[n.name].ID,
			PayloadCode: n.pin, Kind: kind}), "position "+n.name)
	}
	if grouped {
		groups := map[string]int64{}
		for _, n := range pc.tree {
			if n.layout != loaders.LayoutDedicatedPositions || n.parent != "" {
				continue
			}
			gid, ok := groups[n.loader]
			if !ok {
				var err error
				gid, err = db.CreateNodeGroup("PLANTCHECK-GRP " + n.loader)
				testutil.MustNoErr(t, err, "loader group")
				groups[n.loader] = gid
			}
			testutil.MustNoErr(t, db.ReparentNode(byName[n.name].ID, &gid, 0), "group "+n.name)
		}
	}
	return byName
}

// saveLoaders saves every loader of the world once through the loaders page's
// door, with the settings it was made with (PLANTCHECK_GROUPED=saved).
func (pc *plantCheck) saveLoaders(t *testing.T, db *store.DB) {
	t.Helper()
	svc := service.NewLoaderService(db, nil)
	ls, err := db.ListLoaders()
	testutil.MustNoErr(t, err, "the loaders")
	for _, l := range ls {
		testutil.MustNoErr(t, svc.Update(service.LoaderUpdate{ID: l.ID, Name: l.Name, Layout: l.Layout,
			Replenishment: l.Replenishment, FedDirectly: l.FedDirectly, PulledDirectly: l.PulledDirectly}), "save "+l.Name)
	}
}

// plantPayload makes a payload once per database.
func plantPayload(t *testing.T, db *store.DB, code string) {
	t.Helper()
	if code == "" {
		return
	}
	if p, _ := db.GetPayloadByCode(code); p != nil {
		return
	}
	testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: code, Description: code, UOPCapacity: 10}), "payload "+code)
}

// stock stands one bin on every node a leg lifts a resident from: the leg's
// payload (an empty for an empty pickup), on the first child holding none when
// the pickup names a group. With fifo, a full-carrying lift from a dedicated
// home also fills every buffer of that home's loader: the first with an older
// partial of the lift's part, the rest with another part's full.
func (pc *plantCheck) stock(t *testing.T, db *store.DB, byName map[string]*nodes.Node, pp plantPair, fifo bool) {
	t.Helper()
	stocked := map[string]bool{}
	children := map[string][]string{}
	isPosition := map[string]bool{}
	pulledChild := map[string]bool{} // a window of a pulled-directly loader: its empties are the group's
	homeOf := map[string]plantNode{}
	buffersOf := map[string][]string{}
	for _, n := range pc.tree {
		if n.loader != "" && n.parent != "" && pc.fact(n).pulled {
			pulledChild[n.name] = true
		}
		if n.parent != "" {
			children[n.parent] = append(children[n.parent], n.name)
		}
		if n.loader != "" {
			isPosition[n.name] = true // an empty on any live loader position is not a plant empty
		}
		if n.layout == loaders.LayoutDedicatedPositions {
			if n.kind == "buffer" {
				buffersOf[n.loader] = append(buffersOf[n.loader], n.name)
			} else {
				homeOf[n.name] = n
			}
		}
	}
	put := func(at, payload string, empty bool, uop int, loadedAt time.Time) {
		n, ok := byName[at]
		if !ok || stocked[at] {
			return
		}
		stocked[at] = true
		label := fmt.Sprintf("plantcheck-bin-%d", len(stocked))
		if empty || payload == "" {
			makeEmptyBin(t, db, n.ID, label)
			return
		}
		plantPayload(t, db, payload)
		makeLoaderBin(t, db, payload, n.ID, label, uop, loadedAt)
	}
	now := time.Now().UTC()
	var fifoHomes []struct{ home, payload string }
	for _, r := range pp.plans {
		carried := map[string]int{}
		for _, s := range r.Steps {
			switch s.Action {
			case protocol.ActionDropoff:
				carried[s.Node]++
			case protocol.ActionPickup:
				if carried[s.Node] > 0 {
					carried[s.Node]--
					continue
				}
				at := s.Node
				if n, ok := byName[at]; ok && n.IsSynthetic {
					at = ""
					for _, c := range children[s.Node] {
						if !stocked[c] && !(s.Empty && isPosition[c] && !pulledChild[c]) {
							at = c
							break
						}
					}
				}
				if at == "" {
					continue
				}
				payload := s.PayloadCode
				if payload == "" {
					payload = r.PayloadCode
				}
				put(at, payload, s.Empty, 3, now)
				if _, home := homeOf[at]; home && !s.Empty && payload != "" {
					fifoHomes = append(fifoHomes, struct{ home, payload string }{at, payload})
				}
			}
		}
	}
	if !fifo {
		return
	}
	for _, h := range fifoHomes {
		for k, buf := range buffersOf[homeOf[h.home].loader] {
			if k == 0 {
				put(buf, h.payload, false, 3, now.Add(-2*time.Hour))
				continue
			}
			put(buf, "PLANTCHECK-FILL", false, 10, now)
		}
	}
}

// plantLanding is where a leg stands: sent, or its status and cause; then
// every pickup (p) and drop (d) of its stored plan with its node, a vacate
// stamp on a drop marked +v(own), +v(partner) or +v(<kind>).
func plantLanding(t *testing.T, db *store.DB, uuid string) string {
	t.Helper()
	o := prReloadUUID(t, db, uuid)
	state := "sent"
	if o.VendorOrderID == "" {
		state = fmt.Sprintf("%s:%s", o.Status, o.QueueCause)
	}
	steps, _ := decodeSteps(o.StepsJSON)
	var legs []string
	for i, s := range steps {
		switch s.Action {
		case protocol.ActionPickup:
			legs = append(legs, fmt.Sprintf("p%d@%s", i, s.Node))
		case protocol.ActionDropoff:
			mark := ""
			if st := plan.StampHonoured(s); st != nil {
				switch {
				case st.Kind != "":
					mark = "+v(" + st.Kind + ")"
				case st.Partner != 0:
					mark = "+v(partner)"
				default:
					mark = "+v(own)"
				}
			}
			legs = append(legs, fmt.Sprintf("d%d@%s%s", i, s.Node, mark))
		}
	}
	return state + " " + strings.Join(legs, ",")
}

// TestPlantCheck_PlantPairs is the check's one entry point; the script names
// its inputs (the header).
func TestPlantCheck_PlantPairs(t *testing.T) {
	t.Parallel()
	plant, nodesPath, out := os.Getenv("PLANTCHECK_PLANT"), os.Getenv("PLANTCHECK_NODES"), os.Getenv("PLANTCHECK_OUT")
	if plant == "" || nodesPath == "" || out == "" {
		t.Fatal("PLANTCHECK_PLANT, PLANTCHECK_NODES and PLANTCHECK_OUT name the plant run")
	}
	grouped := os.Getenv("PLANTCHECK_GROUPED") == "1"
	saved := os.Getenv("PLANTCHECK_GROUPED") == "saved"
	fifo := os.Getenv("PLANTCHECK_SEED") == "fifo"
	passes := 1
	if v := os.Getenv("PLANTCHECK_PASSES"); v != "" {
		if _, err := fmt.Sscanf(v, "%d", &passes); err != nil || passes < 1 {
			t.Fatalf("PLANTCHECK_PASSES=%q is not a count", v)
		}
	}
	pc := &plantCheck{tree: readPlantNodes(t, nodesPath), loaders: readPlantLoaders(t, os.Getenv("PLANTCHECK_LOADERS"))}
	pairs := readPlantPairs(t, plant, os.Getenv("PLANTCHECK_NORMAL"), os.Getenv("PLANTCHECK_CHANGEOVER"))
	if len(pairs) == 0 {
		t.Fatal("no pairs read: the plant name matches no row of the replay files")
	}
	keys := map[string]bool{}
	for _, pp := range pairs {
		if keys[pp.key] {
			t.Fatalf("two pairs share the key %q: the compare would pair the wrong rows", pp.key)
		}
		keys[pp.key] = true
	}
	debug := os.Getenv("PLANTCHECK_DEBUG") == "1"
	var mu sync.Mutex
	var lines []string
	t.Run("pairs", func(t *testing.T) {
		for i, pp := range pairs {
			i, pp := i, pp
			t.Run(fmt.Sprintf("%03d", i), func(t *testing.T) {
				t.Parallel()
				db := testDB(t)
				byName := pc.world(t, db, grouped)
				if saved {
					pc.saveLoaders(t, db)
				}
				for _, r := range pp.plans {
					for _, s := range r.Steps {
						if s.Node != "" && byName[s.Node] == nil {
							nn := &nodes.Node{Name: s.Node, Enabled: true}
							testutil.MustNoErr(t, db.CreateNode(nn), "unknown node")
							byName[s.Node] = nn
						}
					}
				}
				pc.stock(t, db, byName, pp, fifo)
				d, _ := newTestDispatcherWithResolver(t, db)
				d.DebugLog = nil
				if debug {
					d.DebugLog = func(format string, args ...any) {
						if l := fmt.Sprintf(format, args...); strings.Contains(l, "finder") ||
							strings.Contains(l, "queued") || strings.Contains(l, "place") || strings.Contains(l, "vacated") {
							t.Logf("PLANTCHECK %s | %s", pp.key, l)
						}
					}
				}
				uuids := []string{fmt.Sprintf("pc-%d-a", i), fmt.Sprintf("pc-%d-b", i)}
				for k, r := range pp.plans {
					r.OrderUUID = uuids[k]
					r.SiblingOrderUUID = uuids[1-k]
					if r.Quantity == 0 {
						r.Quantity = 1
					}
					d.HandleComplexOrderRequest(testEnvelope(), &r)
				}
				for p := 0; p < passes; p++ {
					prScanPass(t, d, db, uuids...)
				}
				line := fmt.Sprintf("%s\t%s\tgrouped=%v seed=%s\tA=%s\tB=%s", plant, pp.key, grouped,
					map[bool]string{true: "fifo", false: "plain"}[fifo],
					plantLanding(t, db, uuids[0]), plantLanding(t, db, uuids[1]))
				mu.Lock()
				lines = append(lines, line)
				mu.Unlock()
			})
		}
	})
	if len(lines) != len(pairs) {
		t.Fatalf("%d pairs read, %d outcomes written: a pair's world failed (see above)", len(pairs), len(lines))
	}
	sort.Strings(lines)
	testutil.MustNoErr(t, os.WriteFile(out, []byte(strings.Join(lines, "\n")+"\n"), 0o644), "write "+out)
	t.Logf("PLANTCHECK wrote %d pairs to %s", len(lines), out)
}

// ── THE PAIR PASS, MEASURED ─────────────────────────────────────────────────
//
// Two more probes a lane runs per step, beside the plant pairs: how many
// statements a whole pass of a two-robot pair costs, and whether a pair leaves
// over several passes. Both stand the park walk's world (newParkWorld, stock)
// for the two-robot steady pairs of the routings through a home, in either
// creation order, with the loader's positions in no group and in a plain group
// (groupLoader), and the engine's resolver.

// plantCheckPairs is the two-robot steady pairs of the routings through a home,
// supply (A) first.
func plantCheckPairs(t *testing.T, configs ...string) [][]parkvectors.Case {
	t.Helper()
	cases, err := parkvectors.Cases()
	testutil.MustNoErr(t, err, "the park vectors")
	byName := map[string]parkvectors.Case{}
	for _, c := range cases {
		byName[c.Name] = c
	}
	var out [][]parkvectors.Case
	for _, cfg := range configs {
		a, okA := byName[cfg+"/two_robot/steady/A"]
		b, okB := byName[cfg+"/two_robot/steady/B"]
		if !okA || !okB {
			t.Fatalf("the park vectors have no two-robot steady pair for %s", cfg)
		}
		out = append(out, []parkvectors.Case{a, b})
	}
	return out
}

// plantCheckWorlds is the grouped flags a routing runs in: a routing naming
// GROUP only grouped.
func plantCheckWorlds(cfg string) []bool {
	if strings.Contains(cfg, "group-") {
		return []bool{true}
	}
	return []bool{false, true}
}

// TestPlantCheck_PairPassStatements counts, on the store's counting
// connection (store.OpenCounting, as TestDrain_StatementCount does), the
// statements one whole scan pass of each pair issues, and where it leaves each
// leg. PLANTCHECK_OUT, when set, gets one line per pair and world.
func TestPlantCheck_PairPassStatements(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var lines []string
	for _, unit := range plantCheckPairs(t, "home-staging", "staged", "home-nostage", "group-home-staging") {
		for _, grouped := range plantCheckWorlds(unit[0].Config) {
			for _, returnFirst := range []bool{false, true} {
				unit, grouped, returnFirst := unit, grouped, returnFirst
				name := fmt.Sprintf("%s grouped=%v returnFirst=%v", unit[0].Config, grouped, returnFirst)
				t.Run(name, func(t *testing.T) {
					_, dbCfg := testdb.OpenWithConfig(t)
					cdb, counter, err := store.OpenCounting(dbCfg)
					testutil.MustNoErr(t, err, "counting db")
					t.Cleanup(func() { cdb.Close() })
					w := newParkWorld(t, cdb)
					if grouped {
						w.groupLoader(t, cdb)
					}
					w.stock(t, cdb, unit[0].Role)
					d, _ := newTestDispatcherWithResolver(t, cdb)
					legs := unit
					if returnFirst {
						legs = []parkvectors.Case{unit[1], unit[0]}
					}
					uuids := w.submitUnit(t, d, legs, true)
					counter.Reset()
					prScanPass(t, d, cdb, uuids...)
					n := counter.Count()
					line := fmt.Sprintf("%s\tstatements=%d\t%s=%s\t%s=%s", name, n,
						legs[0].Leg, w.landing(t, cdb, uuids[0]), legs[1].Leg, w.landing(t, cdb, uuids[1]))
					t.Logf("PLANTCHECK STMTS %s\n%s", line, testutil.StatementBreakdown(counter.Statements()))
					mu.Lock()
					lines = append(lines, line)
					mu.Unlock()
				})
			}
		}
	}
	sort.Strings(lines)
	if out := os.Getenv("PLANTCHECK_OUT"); out != "" {
		testutil.MustNoErr(t, os.WriteFile(out, []byte(strings.Join(lines, "\n")+"\n"), 0o644), "write "+out)
	}
}

// TestPlantCheck_NPass runs each pair for up to PLANTCHECK_PASSES passes
// (default 6) and reports the pass it left on, or that it never left, with
// what each leg holds while it waits. PLANTCHECK_OUT, when set, gets one line
// per pair, world and creation order.
func TestPlantCheck_NPass(t *testing.T) {
	t.Parallel()
	passes := 6
	if v := os.Getenv("PLANTCHECK_PASSES"); v != "" {
		if _, err := fmt.Sscanf(v, "%d", &passes); err != nil || passes < 1 {
			t.Fatalf("PLANTCHECK_PASSES=%q is not a count", v)
		}
	}
	var mu sync.Mutex
	var lines []string
	cfgs := []string{"staged", "home-staging", "home-nostage", "produce-staged", "produce-home-staging",
		"produce-home-nostage", "group-home-staging", "produce-group-home-staging"}
	for _, unit := range plantCheckPairs(t, cfgs...) {
		for _, grouped := range plantCheckWorlds(unit[0].Config) {
			for _, withProcess := range []bool{true, false} {
				for _, returnFirst := range []bool{false, true} {
					unit, grouped, withProcess, returnFirst := unit, grouped, withProcess, returnFirst
					name := fmt.Sprintf("%s grouped=%v %s returnFirst=%v", unit[0].Config, grouped,
						parkPinKey("", withProcess), returnFirst)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						db := testDB(t)
						w := newParkWorld(t, db)
						if grouped {
							w.groupLoader(t, db)
						}
						w.stock(t, db, unit[0].Role)
						d, _ := newTestDispatcherWithResolver(t, db)
						legs := unit
						if returnFirst {
							legs = []parkvectors.Case{unit[1], unit[0]}
						}
						uuids := w.submitUnit(t, d, legs, withProcess)
						left := 0
						var held []string
						for p := 1; p <= passes && left == 0; p++ {
							prScanPass(t, d, db, uuids...)
							sent := 0
							held = held[:0]
							for i, u := range uuids {
								o := prReloadUUID(t, db, u)
								if o.VendorOrderID != "" {
									sent++
								}
								c, r, _ := prHoldings(t, db, o.ID)
								held = append(held, fmt.Sprintf("%s(claims=%d,res=%d)", legs[i].Leg, c, r))
							}
							if sent == len(uuids) {
								left = p
							}
						}
						verdict := fmt.Sprintf("left on pass %d", left)
						if left == 0 {
							verdict = fmt.Sprintf("never left in %d passes, holding %s", passes, strings.Join(held, " "))
						}
						line := fmt.Sprintf("%s\t%s\t%s=%s\t%s=%s", name, verdict,
							legs[0].Leg, w.landing(t, db, uuids[0]), legs[1].Leg, w.landing(t, db, uuids[1]))
						mu.Lock()
						lines = append(lines, line)
						mu.Unlock()
					})
				}
			}
		}
	}
	t.Cleanup(func() {
		sort.Strings(lines)
		t.Logf("PLANTCHECK NPASS\n%s", strings.Join(lines, "\n"))
		if out := os.Getenv("PLANTCHECK_OUT"); out != "" {
			testutil.MustNoErr(t, os.WriteFile(out, []byte(strings.Join(lines, "\n")+"\n"), 0o644), "write "+out)
		}
	})
}

// TestPlantCheck_PickStatements counts the statements of the group pick and the
// source on a loader's group (lane m-seat7's pick-probe shapes, brief M's
// seventh answers B4, in the park world): the group's store pick itself
// (GroupResolver.ResolveStore), a source naming the home (the pool) and naming
// the group (tier 1), and one whole scan pass of a return into the group
// (groupPickWorld). PLANTCHECK_OUT, when set, gets one line per shape with its
// answer.
func TestPlantCheck_PickStatements(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var lines []string
	record := func(shape string, n int64, answer string) {
		mu.Lock()
		lines = append(lines, fmt.Sprintf("%s\tstatements=%d\t%s", shape, n, answer))
		mu.Unlock()
	}
	counting := func(t *testing.T) (*store.DB, *store.QueryCounter) {
		_, dbCfg := testdb.OpenWithConfig(t)
		cdb, counter, err := store.OpenCounting(dbCfg)
		testutil.MustNoErr(t, err, "counting db")
		t.Cleanup(func() { cdb.Close() })
		return cdb, counter
	}
	type storeShape struct {
		name    string
		stand   map[string]string
		payload string
	}
	for _, s := range []storeShape{
		{name: "store pick, an empty, HOME and the buffers taken", stand: map[string]string{"HOME": "PART-X", "BUF": "PART-X", "BUF2": "PART-X"}},
		{name: "store pick, a full of X, HOME and the buffers taken", stand: map[string]string{"HOME": "PART-X", "BUF": "PART-X", "BUF2": "PART-X"}, payload: "PART-X"},
		{name: "store pick, a full of X, HOME taken, the buffers free", stand: map[string]string{"HOME": "PART-X"}, payload: "PART-X"},
	} {
		s := s
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			cdb, counter := counting(t)
			w := newParkWorld(t, cdb)
			w.groupLoader(t, cdb)
			for role, p := range s.stand {
				w.put(t, cdb, role, p, "ps-"+strings.ToLower(role), 10)
			}
			gr := &binresolver.GroupResolver{DB: cdb}
			counter.Reset()
			res, err := gr.ResolveStore(w.at(t, cdb, "GROUP"), s.payload, binresolver.UnknownBinType("pick statements"), reservations.Anyone)
			n := counter.Count()
			answer := "error: " + fmt.Sprint(err)
			if err == nil {
				answer = w.role[res.Node.Name]
			}
			t.Logf("PLANTCHECK PICK %s: %s, %d\n%s", s.name, answer, n, testutil.StatementBreakdown(counter.Statements()))
			record(s.name, n, answer)
		})
	}
	for _, source := range []string{"HOME", "GROUP"} {
		source := source
		t.Run("source naming "+source, func(t *testing.T) {
			t.Parallel()
			cdb, counter := counting(t)
			w := newParkWorld(t, cdb)
			w.groupLoader(t, cdb)
			now := time.Now().UTC()
			makeLoaderBin(t, cdb, "PART-X", w.at(t, cdb, "HOME").ID, "ps-home-full", 10, now)
			makeLoaderBin(t, cdb, "PART-X", w.at(t, cdb, "BUF").ID, "ps-buf-partial", 5, now.Add(-2*time.Hour))
			f := plan.NewFinder(cdb, &binresolver.DefaultResolver{DB: cdb}, nil)
			counter.Reset()
			pl := f.Pick(plan.Need{SourceNode: w.node[source], PayloadCode: "PART-X", Intent: plan.IntentFull,
				DeliveryNode: w.node["LINE"], Asker: reservations.Anyone})
			n := counter.Count()
			answer := fmt.Sprintf("none (outcome %d, cause %v)", pl.Outcome, pl.Cause)
			if pl.Bin != nil {
				answer = pl.Bin.Label
			}
			t.Logf("PLANTCHECK PICK source naming %s: %s, %d\n%s", source, answer, n, testutil.StatementBreakdown(counter.Statements()))
			record("source naming "+source, n, answer)
		})
	}
	for _, r := range []groupPickRow{
		{name: "pass, spr: a full, both buffers free", world: "spr", cart: "PART-X"},
		{name: "pass, spr: an empty, both buffers free", world: "spr", cart: ""},
		{name: "pass, unpinned: a full, every member free", world: "unpinned", cart: "PART-X"},
		{name: "pass, group: a full, every member free", world: "group", cart: "PART-X"},
		{name: "pass, group: a full, HOME and the buffers taken", world: "group",
			stand: map[string]string{"HOME": "PART-X", "BUF": "PART-X", "BUF2": "PART-X"}, cart: "PART-X"},
		{name: "pass, group: an empty, every member free", world: "group", cart: ""},
		{name: "pass, group: an empty, HOME and the buffers taken", world: "group",
			stand: map[string]string{"HOME": "PART-X", "BUF": "PART-X", "BUF2": "PART-X"}, cart: ""},
	} {
		r := r
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			cdb, counter := counting(t)
			w, d, uuid := groupPickWorld(t, cdb, r)
			counter.Reset()
			prScanPass(t, d, cdb, uuid)
			n := counter.Count()
			answer := w.landing(t, cdb, uuid)
			t.Logf("PLANTCHECK PICK %s: %s, %d\n%s", r.name, answer, n, testutil.StatementBreakdown(counter.Statements()))
			record(r.name, n, answer)
		})
	}
	t.Cleanup(func() {
		sort.Strings(lines)
		t.Logf("PLANTCHECK PICKS\n%s", strings.Join(lines, "\n"))
		if out := os.Getenv("PLANTCHECK_OUT"); out != "" {
			testutil.MustNoErr(t, os.WriteFile(out, []byte(strings.Join(lines, "\n")+"\n"), 0o644), "write "+out)
		}
	})
}
