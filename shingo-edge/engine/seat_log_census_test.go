package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// seat_log_census_test.go: every write of a seat's state writes its log row.
// A seat's state is its runtime row (process_node_runtime_states) and its pile
// (node_lineside_bucket). The census reads
// every non-test Go file of the Edge module and finds each function whose body
// writes one of those tables (the writers), then walks up from each writer
// through the functions that call it, by name, until it reaches a function
// whose body writes a log row (stationlog.Append or AppendDraw, or a function
// that calls one directly) or one exempt here. A path that reaches a function nothing calls
// without passing either is a writer with no row, and fails, naming the path.

// seatWriteRE is a statement that writes a seat's state.
var seatWriteRE = regexp.MustCompile(`(?is)\b(?:update\s+(?:or\s+\w+\s+)?|insert\s+(?:or\s+\w+\s+)?into\s+|delete\s+from\s+)` +
	`(?:process_node_runtime_states|node_lineside_bucket)\b`)

// seatLogExempt are the functions whose write needs no row, each with its
// reason. An exempt function stops the walk: its callers inherit nothing from
// the writers below it. A function exempt here writes nothing the log's
// readers read of a seat (its cart, count, hold, stop or told stamp), or is
// no door at all.
var seatLogExempt = map[string]string{
	// The order pointers: columns of the runtime row that hold no cart,
	// count, hold, stop or stamp.
	"store/processes/processes.go:SetRuntimeActiveOrder": "the order pointer (active_order_id) only",
	"store/processes/processes.go:SetRuntimeStagedOrder": "the order pointer (staged_order_id) only",
	"store/processes/processes.go:UpdateRuntimeOrders":   "the order pointers only",
	"store/processes/processes.go:ClearRuntimeOrderRefs": "the order pointers only",
	"store/startup.go:clearEndedOrderPointers":           "the order pointers of ended orders, at the start",
	// Columns no log reader reads of a seat (census 1f item 1): the claim the
	// seat draws under, the generation alone, the A/B side bit, and the
	// lineside identity written on its own (beside a bind or a leave it rides
	// that row's transaction where the caller shares one).
	"store/processes/processes.go:SetRuntimeClaim":           "the claim pointer (active_claim_id) only (W3)",
	"store/claim_quarantine.go:QuarantineLoaderClaims":       "the claim pointer of a quarantined loader's claims only (W4)",
	"store/processes/processes.go:RefreshEpoch":              "the generation (active_bin_epoch) alone, forward only (W7)",
	"store/processes/processes.go:SetActivePull":             "the A/B side bit (active_pull) only (W24); a flip rides its RELEASE",
	"store/processes/processes.go:SetRuntimeLinesidePayload": "the lineside identity (lineside_payload_*, lineside_source, lineside_at) only (W15)",
	// A hold set to none beside its drops: the caller's transaction writes each
	// drop's hold_dropped row (engine writeSeatAndDropsIn), which is the hold's
	// end; a hold kept, or one with no drop, is SetSeatHold's own row.
	"store/processes/processes.go:SetSeatHoldBesideDrops": "a hold set to none beside its drops, whose rows record it (TestHoldDrop_EachDropIsOneRow)",
	// Migrations run before anything writes a row.
	"store/migration_v64.go:v64Sweep": "a migration: deletes the rows of nodes already deleted, before the log's first row",
	"store/migration_v68.go:v68Up": "a migration: starts the told stamp, the stamp a catch-up draw after the upgrade " +
		"carries as the seat's last before the stop",
	"store/migration_v70.go:v70Up": "a migration: writes the closed seats' RELEASE rows itself, and starts their " +
		"told stamps before it, so each row's seat after carries the stamp",
	"store/migration_v70.go:v70Down": "a migration's way back: sets closed_bin_id from the log for the release before; " +
		"this build reads no column",
	"store/migration_v73.go:rebuildRuntime": "v73's, v74's and v75's migration: copies every seat's row into the rebuilt " +
		"table, each kept column's value as it was, so no seat's state changes",
	"store/migration_v75.go:v75Down": "a migration's way back: puts the keeper holds back into the runtime row's " +
		"hold columns, which this build reads no column of",
}

// seatLogTestOnly are writers no production code calls: the test fixtures
// seed seats with them. Each must stay without a caller in the module.
var seatLogTestOnly = map[string]bool{
	"store/process_node_runtime.go:SetProcessNodeRuntime":                true,
	"store/process_node_runtime.go:SetProcessNodeRuntimeWithBin":         true,
	"store/process_node_runtime.go:SetProcessNodeRuntimeWithBinAndEpoch": true,
	"store/process_node_runtime.go:SetProcessNodeActiveBinID":            true,
	"store/process_node_runtime.go:ClearProcessNodeActiveBinAndCount":    true,
	"store/process_node_runtime.go:UpdateProcessNodeUOP":                 true,
	"store/process_node_runtime.go:AddPendingUOPDelta":                   true,
}

// fnSite is one function of the module: its key ("file:Func"), its bare name,
// its package's import path, whether it is a method, its body's source, and
// what it refers to: a method by its name after a dot (calls), a function of
// its own package by its bare name (idents), another package's by
// "importpath.Name" (quals).
type fnSite struct {
	key, name, pkg, src string
	method              bool
	calls, idents       map[string]bool
	quals               map[string]bool
}

// refers reports whether c refers to fn: a method by its name after any dot
// (the receiver's type is not resolved), a function by its own package's bare
// name or by its import path and name.
func (c *fnSite) refers(fn *fnSite) bool {
	if fn.method {
		return c.calls[fn.name]
	}
	return (c.pkg == fn.pkg && c.idents[fn.name]) || c.quals[fn.pkg+"."+fn.name]
}

// moduleFuncs parses every non-test Go file of the Edge module (the test's
// CWD is engine/, so ".." is the module root) and returns its functions, and
// the package-level constants and variables whose source writes a seat's
// state, by name.
func moduleFuncs(t *testing.T) ([]*fnSite, map[string]bool) {
	t.Helper()
	var files []string
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == "node_modules" || n == "testdata" || (strings.HasPrefix(n, ".") && path != "..") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			files = append(files, path)
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk shingo-edge")
	sort.Strings(files)
	var fns []*fnSite
	writingNames := map[string]bool{}
	fset := token.NewFileSet()
	for _, path := range files {
		src, err := os.ReadFile(path)
		testutil.MustNoErr(t, err, "read "+path)
		f, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		rel, err := filepath.Rel("..", path)
		testutil.MustNoErr(t, err, "the module path of "+path)
		rel = filepath.ToSlash(rel)
		pkg := "shingoedge/" + filepath.ToSlash(filepath.Dir(rel))
		if filepath.Dir(rel) == "." {
			pkg = "shingoedge"
		}
		imports := map[string]string{}
		for _, im := range f.Imports {
			ip := strings.Trim(im.Path.Value, `"`)
			name := ip[strings.LastIndex(ip, "/")+1:]
			if im.Name != nil {
				name = im.Name.Name
			}
			imports[name] = ip
		}
		text := func(n ast.Node) string {
			return string(src[fset.Position(n.Pos()).Offset:fset.Position(n.End()).Offset])
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				if d.Tok != token.CONST && d.Tok != token.VAR {
					continue
				}
				for _, spec := range d.Specs {
					vs := spec.(*ast.ValueSpec)
					if seatWriteRE.MatchString(text(vs)) {
						for _, n := range vs.Names {
							writingNames[n.Name] = true
						}
					}
				}
			case *ast.FuncDecl:
				if d.Body == nil {
					continue
				}
				fn := &fnSite{key: rel + ":" + d.Name.Name, name: d.Name.Name, pkg: pkg, method: d.Recv != nil,
					src: text(d.Body), calls: map[string]bool{}, idents: map[string]bool{}, quals: map[string]bool{}}
				ast.Inspect(d.Body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.Ident:
						fn.idents[x.Name] = true
					case *ast.SelectorExpr:
						fn.calls[x.Sel.Name] = true
						if id, ok := x.X.(*ast.Ident); ok && imports[id.Name] != "" {
							fn.quals[imports[id.Name]+"."+x.Sel.Name] = true
						}
					}
					return true
				})
				fns = append(fns, fn)
			}
		}
	}
	return fns, writingNames
}

// TestSeatLog_EveryWriterOfASeatWritesItsRow: see the file's comment. A
// function that writes a log row is one whose body calls stationlog.Append,
// or refers to a function whose body does (one hop: a helper that is a method
// must have a name of its own among the module's methods, which are matched
// by name).
func TestSeatLog_EveryWriterOfASeatWritesItsRow(t *testing.T) {
	t.Parallel()
	fns, writingNames := moduleFuncs(t)
	byName := map[string][]*fnSite{}
	for _, fn := range fns {
		byName[fn.name] = append(byName[fn.name], fn)
	}
	appendRE := regexp.MustCompile(`\bstationlog\.Append\w*\(`)
	var helpers []*fnSite
	for _, fn := range fns {
		if appendRE.MatchString(fn.src) && !strings.HasPrefix(fn.key, "store/stationlog/") {
			helpers = append(helpers, fn)
		}
	}
	for _, h := range helpers {
		if !h.method {
			continue
		}
		var keys []string
		for _, fn := range byName[h.name] {
			if fn.method {
				keys = append(keys, fn.key)
			}
		}
		if len(keys) > 1 {
			sort.Strings(keys)
			t.Errorf("the method %s writes a log row and its name is not its own (%s): rename it, so a call by that name is a call of it",
				h.name, strings.Join(keys, ", "))
		}
	}
	writesRow := func(fn *fnSite) bool {
		if appendRE.MatchString(fn.src) {
			return true
		}
		for _, h := range helpers {
			if h != fn && fn.refers(h) {
				return true
			}
		}
		return false
	}
	var writers []*fnSite
	for _, fn := range fns {
		if strings.HasPrefix(fn.key, "store/stationlog/") {
			continue
		}
		hit := seatWriteRE.MatchString(fn.src)
		for name := range writingNames {
			if fn.calls[name] || fn.idents[name] {
				hit = true
			}
		}
		if hit {
			writers = append(writers, fn)
		}
	}
	sort.Slice(writers, func(i, j int) bool { return writers[i].key < writers[j].key })
	if len(writers) < 20 {
		t.Fatalf("the census found %d writers of a seat's state: its needle stopped matching (the K3 census counted 27)", len(writers))
	}
	// callers of fn: every function that names it, other than itself.
	callers := func(fn *fnSite) []*fnSite {
		var out []*fnSite
		for _, c := range fns {
			if c != fn && c.refers(fn) {
				out = append(out, c)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
		return out
	}
	reached := map[string]bool{}
	var offenders []string
	for _, w := range writers {
		seen := map[string]bool{}
		var walk func(fn *fnSite, path []string) []string
		walk = func(fn *fnSite, path []string) []string {
			reached[fn.key] = true
			if _, ok := seatLogExempt[fn.key]; ok {
				return nil
			}
			if seatLogTestOnly[fn.key] {
				if up := callers(fn); len(up) > 0 {
					t.Errorf("%s is listed as a test fixture's writer and %s calls it: write its row, or call another", fn.key, up[0].key)
				}
				return nil
			}
			if writesRow(fn) || seen[fn.key] {
				return nil
			}
			seen[fn.key] = true
			path = append(path, fn.key)
			up := callers(fn)
			if len(up) == 0 {
				return path
			}
			for _, c := range up {
				if p := walk(c, path); p != nil {
					return p
				}
			}
			return nil
		}
		if p := walk(w, nil); p != nil {
			offenders = append(offenders, strings.Join(p, " <- "))
		}
	}
	for _, o := range offenders {
		t.Errorf("a seat write with no log row: %s. Write the row in the write's transaction (stationlog.Append, "+
			"or a helper that calls it), or exempt the writer in seatLogExempt by name with the reason", o)
	}
	for key, why := range seatLogExempt {
		if !reached[key] {
			t.Errorf("%s is exempt (%s) but no seat write reaches it: delete the exemption", key, why)
		}
	}
	for key := range seatLogTestOnly {
		if !reached[key] {
			t.Errorf("%s is listed as a test fixture's writer but no seat write reaches it: delete the line", key)
		}
	}
}

// keeperRowWriteRE is a statement that writes a keeper row (keeper_states).
var keeperRowWriteRE = regexp.MustCompile(`(?is)\b(?:update\s+(?:or\s+\w+\s+)?|insert\s+(?:or\s+\w+\s+)?into\s+|delete\s+from\s+)` +
	`keeper_states\b`)

// keeperRowDoors is every function that writes a keeper row, every store
// function that calls one, and the first function outside the store that
// calls either: each hold, restart and end of a keeper, named with what it
// is. A new one fails TestKeeperRows_EveryWriterAndRestartIsNamed until it is
// named here.
var keeperRowDoors = map[string]string{
	// The statements.
	"store/processes/keeper_state.go:HoldKeeper":          "a hold, never below the kind held",
	"store/processes/keeper_state.go:SettleCancelHold":    "Core's word on who cancelled, applied to the retry the order's end wrote",
	"store/processes/keeper_state.go:restartKeepers":      "every restart's one statement",
	"store/processes/keeper_state.go:EndIdleHolds":        "the idle rule's holds ended by a counted part",
	"store/processes/keeper_state.go:TakeIdleHolds":       "Core's give-ups made the idle rule's, at a stop",
	"store/processes/keeper_state.go:dropKeepers":         "a position retired or demoted: its rows go, but for one naming a spot its line left",
	"store/processes/keep_staged_spots.go:LeaveSpot":      "a spot no line keeps now, on the row of the line that left it",
	"store/processes/keep_staged_spots.go:ForgetLeftSpot": "a left spot done with, and a retired position's row with its last",
	"store/migration_v75.go:v75MoveAutoReorder":           "v75: the auto-reorder holds moved into the rows",
	"store/migration_v75.go:v75MoveKeepStaged":            "v75: the keep-staged stops moved into the rows",
	// The store's doors to them.
	"store/processes/keeper_state.go:RestartKeepers":               "a person's restart at one position",
	"store/processes/keeper_state.go:RestartAutoReorderAtCoreNode": "auto-reorder restarted at a core node's positions",
	"store/processes/keeper_state.go:RestartChangedPositions":      "both keepers restarted where a changeover changed",
	"store/process_nodes.go:DeleteProcessNode":                     "processes.DeleteNode",
	"store/processes/processes.go:DeleteNode":                      "dropKeepers, a position retired",
	"store/processes/seats.go:DemoteNode":                          "dropKeepers, a position kept as a seat",
	"store/processes/keep_staged_spots.go:leaveMoved":              "LeaveSpot for each spot a claim save left",
	"store/processes/keep_staged_spots.go:CheckKeepStagedSpots":    "leaveMoved, last in a claim save",
	"store/processes/claims.go:UpsertClaimChecked":                 "a claim saved: CheckKeepStagedSpots",
	"store/processes/claims.go:DeleteClaimChecked":                 "a claim dropped: CheckKeepStagedSpots",
	"store/processes/styles.go:CloneStyle":                         "a style copied: CheckKeepStagedSpots, leaving none",
	"store/style_node_claims.go:UpsertStyleNodeClaim":              "processes.UpsertClaimChecked",
	"store/style_node_claims.go:DeleteStyleNodeClaim":              "processes.DeleteClaimChecked",
	"store/styles.go:CloneStyle":                                   "processes.CloneStyle",
	// The holds.
	"orders/keeper_hold.go:holdKeeperAt": "an order's end: a person's cancel, a failure, a skip of a " +
		"keep-staged order, Core's own cancel",
	"orders/keeper_hold.go:settleCancelHold": "order.cancelled: an admin's cancel a person's hold; a partner's or a " +
		"recovery's none",
	"engine/idle_cancel.go:sendBackParked": "the idle rule's hold as it sends the waiting robots back",
	// The restarts: a person's word, or a changeover where it changed.
	"engine/reorder_go.go:restartAtRequest":      "a person's REQUEST: both keepers",
	"engine/keep_staged_keeper.go:RestartKeeper": "the tile's chip: one keeper",
	"engine/flow_compose.go:saveFlowTx": "Processes turning a claim's auto-reorder on, and the keep-staged spots " +
		"the save left",
	"engine/operator_changeover_cutover.go:finalizeChangeoverRow": "a cutover: the positions it changed",
	"engine/idle_cancel.go:endIdleOffs":                           "the idle rule's holds ended by a part",
	"engine/idle_cancel.go:takeIdleHolds":                         "Core's give-ups made the idle rule's at a stop",
	"service/process_service.go:DeleteNode":                       "a position's retire (Engine.RetireNode)",
	"service/station_seats.go:retireNode":                         "the station editor's take-off",
	"service/station_service.go:releaseRemovedPositions":          "the station editor's save: kept as a seat or retired",
	// The keep-staged spots left with no line.
	"engine/keep_staged_changeover.go:leaveSpots": "a START's and a CANCEL's",
	"engine/keep_staged_keeper.go:forgetLeftSpot": "one Core cleared, a line keeps again, or a person's stop leaves",
	"service/style_service.go:UpsertClaim":        "a claim saved",
	"service/style_service.go:DeleteClaim":        "a claim dropped",
	"service/style_service.go:Clone":              "a style copied, leaving none",
}

// TestKeeperRows_EveryWriterAndRestartIsNamed: see keeperRowDoors. The walk
// goes up from each writer through the functions that call it, by name, while
// they are in the store, and stops at the first caller outside it, and at a
// migration, which only the migration chain runs.
func TestKeeperRows_EveryWriterAndRestartIsNamed(t *testing.T) {
	t.Parallel()
	fns, _ := moduleFuncs(t)
	found := map[string]bool{}
	var walk func(fn *fnSite)
	walk = func(fn *fnSite) {
		if found[fn.key] {
			return
		}
		found[fn.key] = true
		if !strings.HasPrefix(fn.key, "store/") || strings.HasPrefix(fn.key, "store/migration_") {
			return
		}
		for _, c := range fns {
			if c != fn && c.refers(fn) {
				walk(c)
			}
		}
	}
	writers := 0
	for _, fn := range fns {
		if keeperRowWriteRE.MatchString(fn.src) {
			writers++
			walk(fn)
		}
	}
	if writers < 8 {
		t.Fatalf("the census found %d writers of a keeper row: its needle stopped matching (it counted 8)", writers)
	}
	var keys []string
	for key := range found {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if _, ok := keeperRowDoors[key]; !ok {
			t.Errorf("%s writes a keeper row, or holds, restarts or ends a keeper through one, and keeperRowDoors does not "+
				"name it: name it there with what it does", key)
		}
	}
	for key, what := range keeperRowDoors {
		if !found[key] {
			t.Errorf("%s is named in keeperRowDoors (%s) but writes no keeper row and calls no writer: delete the line",
				key, what)
		}
	}
}
