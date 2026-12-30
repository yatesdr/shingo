// The tests in this file hold the uop verbs' chokepoints by reading every
// production file of shingo-edge for the raw calls they replace.

package uop

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestArch_NoDirectRecordBinOrRecordBucket asserts that no production file
// outside shingo-edge/uop calls the sink's deleted .RecordBin( or .RecordBucket(
// record methods: every emission goes through a verb
// named for its plant event (Consumed, Produced, Fallthrough,
// CaptureToLineside, PilesChanged, ResendLevels), not a raw call with a
// hand-picked reason. Test files are exempt; so is uop, whose accumulator
// marks through its private markBucket.
func TestArch_NoDirectRecordBinOrRecordBucket(t *testing.T) {
	t.Parallel()
	root := edgeRepoRoot(t)
	var bad []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// The uop package marks through its private markBucket.
			if filepath.Base(path) == "uop" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		if strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(data)
		// The methods with no receiver: the engine reaches the sink through
		// Engine.deltaSink, a local or a parameter, and each is caught.
		for _, pat := range []string{
			".RecordBin(",
			".RecordBucket(",
		} {
			if strings.Contains(text, pat) {
				rel, _ := filepath.Rel(root, path)
				bad = append(bad, rel+" contains "+pat)
			}
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk")
	if len(bad) > 0 {
		t.Errorf("direct RecordBin/RecordBucket calls found outside uop/:\n  %s\n\n"+
			"Every delta emission must route through a named verb on uop.Mutator.\n"+
			"Add a new verb if needed; don't bypass.", strings.Join(bad, "\n  "))
	}
}

// TestArch_PileWritersAreKnown pins the set of production files that write
// node_lineside_bucket. Every write to a pile must mark its level dirty so Core's
// mirror follows: the capture and the tick mark through their verbs, and the
// strand, the admin Clear and a node retire hand their keys to PilesChanged. A
// new writer outside this set is a pile Core never hears about; add it here
// only together with its mark.
func TestArch_PileWritersAreKnown(t *testing.T) {
	t.Parallel()
	root := edgeRepoRoot(t)
	allowed := map[string]bool{
		filepath.Join("store", "lineside", "lineside.go"):   true, // Capture, Drain, DeleteByID, StrandProcess
		filepath.Join("store", "processes", "processes.go"): true, // Delete, DeleteNode (the engine sends the levels)
	}
	var bad []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if allowed[rel] {
			return nil
		}
		text := string(data)
		for _, pat := range []string{
			"INSERT INTO node_lineside_bucket",
			"UPDATE node_lineside_bucket",
			"DELETE FROM node_lineside_bucket",
		} {
			if strings.Contains(text, pat) {
				bad = append(bad, rel+" contains "+pat)
			}
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk")
	if len(bad) > 0 {
		t.Errorf("node_lineside_bucket written outside the known writer set:\n  %s\n\n"+
			"A pile write must mark its level dirty (uop.Mutator.PilesChanged or a capture/tick verb).",
			strings.Join(bad, "\n  "))
	}
}

// TestArch_ActiveBinPointerWritersAreKnown pins the set of production files
// that write the process_node_runtime_states slot-lifecycle columns (the
// active-bin pointer, the cached count, the stamp) through the raw store
// setters. Engine code goes through the uop verbs, so the call site names the
// plant event. The one engine file allowed, handler_bin_epoch_refresh.go, is a
// stamp-only refresh: the bin stays, and no identity or count changes hands.
func TestArch_ActiveBinPointerWritersAreKnown(t *testing.T) {
	t.Parallel()
	root := edgeRepoRoot(t)
	allowed := map[string]bool{
		filepath.Join("uop", "mutator.go"):                      true, // the verbs
		filepath.Join("uop", "store_iface.go"):                  true, // the surface they write through
		filepath.Join("store", "process_node_runtime.go"):       true, // the delegates
		filepath.Join("engine", "handler_bin_epoch_refresh.go"): true, // stamp-only refresh, documented
	}
	patterns := []string{
		"SetProcessNodeActiveBinID(",
		"ClearProcessNodeActiveBinAndCount(",
		"LeaveProcessNodeSeat(",
		"SetProcessNodeRuntime(",
		"SetProcessNodeRuntimeWithBin(",
		"SetProcessNodeRuntimeWithBinAndEpoch(",
		"SetProcessNodeCountFromCoreIn(",
		"RefreshProcessNodeEpoch(",
		// The landing's bind.
		".BindLandingAt(",
		".BindLandingIn(",
	}

	var bad []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		if allowed[rel] {
			return nil
		}
		text := string(data)
		for _, pat := range patterns {
			if strings.Contains(text, pat) {
				bad = append(bad, rel+" calls "+pat+"...) directly")
			}
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk")
	if len(bad) > 0 {
		t.Errorf("runtime slot columns written outside the known writer set:\n  %s\n\n"+
			"Route the write through a uop verb (mutator.go) so the plant event is named at "+
			"the call site and the lineside identity moves with the carrier.",
			strings.Join(bad, "\n  "))
	}
}

// TestArch_ResidentPayloadHasOneDoorway pins the chokepoint: the resident
// identity is written from one place, so "who last said what this carrier is"
// has an answer. The patterns: the store doors the doorway calls, and the SQL
// column, assigned only in the doorway's statement
// (processes.SetRuntimeLinesidePayload).
//
// Scar: active_claim_id, which the identity replaced as "what stands here",
// is written by many paths, most of them stamping the requested style, with
// nothing recording which spoke last. That is how an ordinary recovery action
// came to re-aim a cell's idea of what was standing on it.
func TestArch_ResidentPayloadHasOneDoorway(t *testing.T) {
	t.Parallel()
	root := edgeRepoRoot(t)
	patterns := map[string]map[string]bool{
		"SetProcessNodeRuntimeLinesidePayload": {
			filepath.Join("engine", "lineside_carrier_doorway.go"): true,
			filepath.Join("store", "process_node_runtime.go"):      true,
		},
		"lineside_payload_code=": {
			filepath.Join("store", "processes", "processes.go"): true,
		},
	}

	var bad []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		rel, _ := filepath.Rel(root, path)
		if rel == filepath.Join("store", "processes", "processes.go") {
			if n := strings.Count(string(data), "lineside_payload_code="); n != 1 {
				bad = append(bad, fmt.Sprintf("%s assigns lineside_payload_code= in %d statements, want 1 "+
					"(the doorway's SetRuntimeLinesidePayload)", rel, n))
			}
		}
		for pat, patAllowed := range patterns {
			if !strings.Contains(string(data), pat) {
				continue
			}
			if !patAllowed[rel] {
				bad = append(bad, rel+" writes "+pat)
			}
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk")
	if len(bad) > 0 {
		t.Errorf("the lineside identity is written outside its doorway:\n  %s\n\n"+
			"Route it through Engine.recordLinesideCarrier and name the source — a departure "+
			"goes through Engine.carrierLeft, which calls it. A field several paths write "+
			"without saying which spoke last is the defect this replaced, not a shape to "+
			"reintroduce.",
			strings.Join(bad, "\n  "))
	}
}

// TestArch_CarrierLeavesThroughOneVerb pins "the carrier left" to one verb.
// Engine.leaveSeat (engine/carrier_left.go) clears the pointer and the count
// through uop.LeaveSeat and records the departure through the lineside
// doorway; no other production file may call LeaveSeat on the sink, or record
// a departure on its own: a second caller is a door that nulls active_bin_id
// and can forget the identity. Tests are exempt. A number Core set for a bin
// has one door too (Engine.countAtRow, engine/count_fence.go): a second caller of
// the sink's CountFromCore, or of the store's statement, would write a seat beside
// the count lock and the row the number is as of.
func TestArch_CarrierLeavesThroughOneVerb(t *testing.T) {
	t.Parallel()
	root := edgeRepoRoot(t)
	verb := filepath.Join("engine", "carrier_left.go")
	// The store's delegate runs the statement of the same name
	// (processes.LeaveSeat) that the sink's verb reaches through uop's store
	// surface: not a call on the sink.
	delegates := filepath.Join("store", "process_node_runtime.go")
	// The sink's methods with no receiver, so a call is caught whatever names
	// the sink: Engine.deltaSink, a local, a parameter.
	patterns := []struct{ text, alsoAllowed string }{
		{".LeaveSeat(", delegates},
		{"domain.CarrierDeparted", ""},
		{".CountFromCore(", filepath.Join("engine", "count_fence.go")},
		{".SetCountFromCore(", delegates},
	}
	var bad []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if filepath.Base(path) == "uop" {
				return filepath.SkipDir // the verb's pointer/count half lives here
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		if rel == verb {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		for _, pat := range patterns {
			if rel != pat.alsoAllowed && strings.Contains(string(data), pat.text) {
				bad = append(bad, rel+" uses "+pat.text)
			}
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk")
	if len(bad) > 0 {
		t.Errorf("a carrier departure, or a count of Core's, outside its verb:\n  %s\n\n"+
			"Call Engine.leaveSeat with the cart the act read (carrierLeftAsSeen or carrierLeftIfBound when countMu is not "+
			"held) — it clears the pointer and the count and records the departure through the lineside doorway, so the "+
			"identity cannot be left behind; write a number Core set through Engine.countAtRow.",
			strings.Join(bad, "\n  "))
	}
}

// TestArch_TheClosedCartHasOneReader pins who reads and writes a seat's closed cart
// (closed_cart, read by stationlog.ClosedCartSQL and written by AppendSeat): the
// store's statements, the log's own rows, the verbs that end it
// (engine/carrier_left.go, through the field), and nothing else. Every other reader reads ActiveBinID, which a
// produce RELEASE clears, so it reads the seat empty, as the board shows it.
// It reads code, not comments: a field read (x.ClosedBinID), a call of
// ClosedCartSQL, or a string naming the column, a log row's closed flag, or the
// column v70 dropped (closed_bin_id, left only in the migrations that made and moved
// it and the boot's shape check). Tests are exempt.
func TestArch_TheClosedCartHasOneReader(t *testing.T) {
	t.Parallel()
	root := edgeRepoRoot(t)
	fieldAllowed := map[string]bool{
		filepath.Join("engine", "carrier_left.go"):          true, // holdsClosed, the verbs that end it
		filepath.Join("store", "processes", "processes.go"): true, // the scan
	}
	readAllowed := map[string]bool{
		filepath.Join("store", "processes", "processes.go"):   true, // the statements
		filepath.Join("store", "stationlog", "stationlog.go"): true, // the read, its one writer, a row's seat after it
	}
	columnAllowed := map[string]bool{
		filepath.Join("store", "migration_v67.go"): true, // its DDL
		filepath.Join("store", "migration_v70.go"): true, // the move to the log, and its way back
		filepath.Join("store", "migration_v86.go"): true, // the move to the seat's row, and its way back
		filepath.Join("store", "migrations.go"):    true, // the migrations' names
		filepath.Join("store", "boot_check.go"):    true, // the pre-merge numbering's shape, read before a start
	}
	var bad []string
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if perr != nil {
			return perr
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if x.Sel.Name == "ClosedBinID" && !fieldAllowed[rel] {
					bad = append(bad, fmt.Sprintf("%s reads .ClosedBinID", fset.Position(x.Pos())))
				}
			case *ast.Ident:
				if x.Name == "ClosedCartSQL" && !readAllowed[rel] {
					bad = append(bad, fmt.Sprintf("%s reads the seat's closed cart (ClosedCartSQL)", fset.Position(x.Pos())))
				}
			case *ast.BasicLit:
				if x.Kind != token.STRING {
					break
				}
				if strings.Contains(x.Value, "closed_bin_id") && !columnAllowed[rel] {
					bad = append(bad, fmt.Sprintf("%s names closed_bin_id, the closed cart's old home", fset.Position(x.Pos())))
				}
				if strings.Contains(x.Value, "closed_cart") && !strings.Contains(x.Value, "closed_cart_left") &&
					rel != filepath.Join("store", "stationlog", "stationlog.go") && !columnAllowed[rel] {
					bad = append(bad, fmt.Sprintf("%s names closed_cart", fset.Position(x.Pos())))
				}
				if strings.Contains(x.Value, "after.closed") && !readAllowed[rel] && !columnAllowed[rel] {
					bad = append(bad, fmt.Sprintf("%s reads the log's closed flag", fset.Position(x.Pos())))
				}
			}
			return true
		})
		return nil
	})
	testutil.MustNoErr(t, err, "walk")
	if len(bad) > 0 {
		t.Errorf("a reader of the closed cart outside its verbs:\n  %s\n\n"+
			"Read the seat's open cart (ActiveBinID) to read the seat as every page does, or put the reader beside "+
			"Engine.closedCartLeft in engine/carrier_left.go and pin what it changes on the board.",
			strings.Join(bad, "\n  "))
	}
}

// edgeRepoRoot returns the absolute path to shingo-edge/ by walking upward
// from the test's working directory to a go.mod that declares the shingoedge
// module.
func edgeRepoRoot(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	testutil.MustNoErr(t, err, "getwd")
	dir := cwd
	for {
		modPath := filepath.Join(dir, "go.mod")
		if data, err := os.ReadFile(modPath); err == nil {
			if strings.Contains(string(data), "module shingoedge") {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("no shingoedge go.mod found walking up from %s", cwd)
		}
		dir = parent
	}
}

// rawCountReaders is every function that reads a seat's stored count
// (RuntimeState.RemainingUOPCached, or its column in a statement outside the
// store). That number does not know of a COUNT, LOAD or CLEAR pressed at the
// seat that Core has not answered.
var rawCountReaders = []string{
	"domain.ClaimPartOnHand",
	"domain.EmptyOfAnotherPart",
	"domain.HoldsAnotherPartsParts",
	"engine.SimMachineReady",
	"engine.asOfItsRow",
	"engine.binNotDone",
	"engine.carryFlipBucket",
	"engine.drainOf",
	"engine.evacDispositionForTask",
	"engine.finalizeDepartingProduce",
	"engine.flipTargetReady",
	"engine.materialCount",
	"engine.pressed",
	"engine.produceOrigin",
	"engine.produceRequest",
	"engine.requestAtLoader",
	"engine.runtimeRemaining",
	"engine.seatInput",
	"engine.writeAct",
	"service.SeatOfferFacts",
	"service.servedHave",
	"store/processes.SeatAsReadOf",
	"store/processes.scanRuntime",
	"uop.BuildProtocolDisposition",
	"uop.ComputeReleaseRemainingUOP",
}

// TestArch_TheSeatsRawCountHasNoNewReader: rawCountReaders is who reads the raw
// count, and it only shrinks. A reader that decides something takes the seat as
// its people left it (engine asPressed). The store's own SQL is not looked at,
// nor are tests.
func TestArch_TheSeatsRawCountHasNoNewReader(t *testing.T) {
	t.Parallel()
	root := edgeRepoRoot(t)
	reads := map[string]bool{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		rel, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			name := "a declaration of " + filepath.Base(path)
			if fn, ok := decl.(*ast.FuncDecl); ok {
				name = fn.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				field, _ := n.(*ast.SelectorExpr)
				sql, _ := n.(*ast.BasicLit)
				if field != nil && field.Sel.Name == "RemainingUOPCached" ||
					sql != nil && sql.Kind == token.STRING && strings.Contains(sql.Value, "remaining_uop_cached") &&
						!strings.HasPrefix(rel, "store") && !strings.HasPrefix(sql.Value, "`json:") {
					reads[rel+"."+name] = true
				}
				return true
			})
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk")
	listed := map[string]bool{}
	for _, r := range rawCountReaders {
		listed[r] = true
		if !reads[r] {
			t.Errorf("%s no longer reads the raw count: take it off rawCountReaders", r)
		}
	}
	for r := range reads {
		if !listed[r] {
			t.Errorf("%s reads the raw count of a seat, which a waiting press has changed already: read the seat as pressed (engine asPressed)", r)
		}
	}
}
