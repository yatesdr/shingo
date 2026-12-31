package service

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestArch_EveryArrivalWriterAnnouncesOrIsNamed pins that every Core writer
// that moves a bin at a node, onto it or off it, tells the Edges through the
// one sender of the cart word (sendCartWord, or its hook forms OnPlaced /
// LandingHook and OnLeft / leftHook) in the move's transaction, or is named
// here with the reason it does not. The census walks every non-test Core file
// for a statement that writes bins.node_id or inserts a bin, and fails on one
// not in the table; the call checks read each telling writer's body (or the
// body that tells for it) for its call, so deleting one fails here. It also
// holds the sender to one: its arms and the three words' wire are reached from
// nowhere else. It reads function bodies as text, comments included.
func TestArch_EveryArrivalWriterAnnouncesOrIsNamed(t *testing.T) {
	t.Parallel()

	type writer struct {
		// calls is the text whose presence in the function body is the word;
		// empty for a writer told elsewhere or named.
		calls string
		// toldBy is the function whose body tells for this writer, and the text
		// that does it, for a writer whose word another body writes.
		toldBy [2]string
		// why is the reason, for every row.
		why string
	}
	// The statements that write where a bin is, by function.
	writers := map[string]writer{
		// ── Writers whose placement is announced ──
		"store/internal/helpers/place_bin.go:PlaceBinTx": {
			why: "THE placement; it returns what its UPDATE moved (helpers.Placed), and every caller announces it (placeCallers below)"},
		"store/bins/bins.go:move": {calls: "onPlaced(tx, placed)",
			why: "the hand move's statement; MoveByHandAnnounced passes the word (BinService.move, so Move, the engine's carrier parking, onto a synthetic deck node where nothing is sent, and MoveByHand, which also tells the node the bin left, releasedFrom). MoveAndClearStaging passes nil and has no production caller"},
		"store/bins/bins.go:RecoverToNode": {calls: "onPlaced(tx, placed)",
			why: "the recovery's statement; RecoverTransitAnomaly passes the word: a person placed the found carrier"},
		"store/bins/bins.go:CreateAt": {calls: "onPlaced(tx, placed)",
			why: "the creates on Core's bins pages (BinService.Create, CreateBatch): a bin made at a seat lands there"},
		"store/bins/bins.go:Retire": {calls: "onLeft(tx, left)",
			why: "node_id=NULL; BinService.Retire passes the word, so the seat the carrier left is told"},

		// ── Told by another body ──
		"store/internal/helpers/helpers.go:EvictStaleGhostBinsTx": {
			toldBy: [2]string{"service/bin_landing.go:sendCartWord", "p.Evicted"},
			why:    "moves a ghost OFF the node to _TRANSIT inside the placement; the placement's word tells the node each ghost left"},
		"store/bins/bins.go:LiftToTransitTx": {
			toldBy: [2]string{"service/bin_service.go:liftTx", "s.sendCartWord("},
			why:    "the lift, to _TRANSIT; its word is the pickup, written in its transaction (BinService.Lift, SetDownByHand)"},

		// ── Named, not told ──
		"store/bins/bins.go:MoveToTransit": {why: "the old lift, to _TRANSIT; no production caller (BinService.Lift is the lift); test fixtures"},
		"store/bins/bins.go:TakeOffDeck":   {why: "a deck read empty moves the bin to _TRANSIT; no seat"},
		"store/bins/bins.go:Create": {
			why: "the seeder's and the test fixtures' create (the seeder seeds the Edge directly); Core's pages create through CreateAt"},
	}

	// Every caller of the placement primitive, and the call that announces
	// what it placed; plus the callers that hand the verb to a store writer.
	placeCallers := map[string]string{
		"service/bin_service.go:applyArrival":                       "s.sendCartWord(",
		"service/bin_service.go:PlaceObserved":                      "s.sendCartWord(",
		"service/bin_service.go:placeByHandTx":                      "s.sendCartWord(",
		"store/order_bins.go:ApplyMultiBinArrival":                  "onPlaced(tx, placed)",
		"store/recovery/recovery.go:RepairConfirmedOrderCompletion": "onPlaced(tx, placed)",
		"store/order_bins.go:PlaceBinTx":                            "return helpers.PlaceBinTx(tx, p)",
	}
	callers := map[string]string{
		"service/bin_service.go:move":                       "s.sendCartWord(",
		"service/bin_service.go:MoveByHand":                 "s.releasedFrom(",
		"service/bin_service.go:releasedFrom":               "s.sendCartWord(",
		"service/bin_service.go:RecoverTransitAnomaly":      "s.sendCartWord(",
		"service/bin_service.go:Retire":                     "s.leftHook(",
		"service/bin_service.go:Create":                     "s.LandingHook(",
		"service/bin_service.go:CreateBatch":                "s.LandingHook(",
		"service/bin_landing.go:LandingHook":                "s.sendCartWord(",
		"service/bin_landing.go:leftHook":                   "s.sendCartWord(",
		"service/bin_landing.go:ApplyMultiBinArrival":       "s.LandingHook(",
		"engine/recovery_service.go:ReapplyOrderCompletion": "LandingHook(",
	}

	root := filepath.Join("..")
	writeRE := regexp.MustCompile(`(?is)(update\s+bins\b[^` + "`" + `]{0,600}?\bnode_id\s*=)|(insert\s+into\s+bins\s*\()`)
	found := map[string]bool{}
	bodies := funcBodies(t, root, []string{"."}, "schema")
	for key, body := range bodies {
		if writeRE.MatchString(body) {
			found[key] = true
		}
	}
	if !found["store/internal/helpers/place_bin.go:PlaceBinTx"] {
		t.Fatal("the census did not find the placement primitive's own node_id write; the needle no longer matches and every assertion here is vacuous")
	}

	var unlisted []string
	for key := range found {
		if _, ok := writers[key]; !ok {
			unlisted = append(unlisted, key)
		}
	}
	sort.Strings(unlisted)
	for _, key := range unlisted {
		t.Errorf("%s writes where a bin is and is not in the landing census. Tell the Edges through "+
			"the one sender (service.BinService.sendCartWord, or OnPlaced / OnLeft from the store), in the "+
			"move's transaction, or name it here with the reason its seat is not told.", key)
	}
	for key, w := range writers {
		if !found[key] {
			t.Errorf("%s is in the landing census but no longer writes a bin's node; remove its row "+
				"or repoint it", key)
			continue
		}
		if w.calls != "" && !strings.Contains(bodies[key], w.calls) {
			t.Errorf("%s no longer calls %q: a carrier it moves is not told", key, w.calls)
		}
		if by := w.toldBy; by[0] != "" && !strings.Contains(bodies[by[0]], by[1]) {
			t.Errorf("%s is told by %s, which no longer holds %q: a carrier it moves is not told", key, by[0], by[1])
		}
	}
	placeRE := regexp.MustCompile(`\bPlaceBinTx\(`)
	for key, body := range bodies {
		if key == "store/internal/helpers/place_bin.go:PlaceBinTx" || !placeRE.MatchString(body) {
			continue
		}
		call, ok := placeCallers[key]
		if !ok {
			t.Errorf("%s places a bin through PlaceBinTx and is not in the landing census: tell "+
				"what it placed (sendCartWord / OnPlaced) in its transaction, or name it", key)
			continue
		}
		if !strings.Contains(body, call) {
			t.Errorf("%s no longer calls %q: a carrier it places is not told", key, call)
		}
	}
	for key := range placeCallers {
		if !placeRE.MatchString(bodies[key]) {
			t.Errorf("%s is listed as a PlaceBinTx caller and no longer calls it; remove its row", key)
		}
	}
	for key, call := range callers {
		if !strings.Contains(bodies[key], call) {
			t.Errorf("%s no longer passes the cart word (%q)", key, call)
		}
	}
	// The engine reaches the multi-bin settle only through BinService, which
	// passes the verb; a direct store call would settle unannounced.
	for key, body := range bodies {
		if strings.HasPrefix(key, "engine/") && strings.Contains(body, "e.db.ApplyMultiBinArrival(") {
			t.Errorf("%s calls the store's multi-bin settle directly; go through "+
				"BinService.ApplyMultiBinArrival so each bin's landing is written", key)
		}
	}
	// One sender: the word's arms are reached only through sendCartWord (the
	// landing's write also from Reseat, which re-announces and moves nothing),
	// and each word's wire is written only in its arm.
	const sender = "service/bin_landing.go:sendCartWord"
	only := []struct {
		text string
		in   []string
	}{
		{"s.announceLanding(", []string{sender}},
		{"s.sendReleased(", []string{sender}},
		{"s.sendPickup(", []string{sender}},
		{"s.sendLanding(", []string{"service/bin_landing.go:announceLanding", "service/bin_landing.go:Reseat"}},
		{"protocol.SubjectBinLanded", []string{"service/bin_landing.go:sendLanding"}},
		{"protocol.SubjectBinPickedUp", []string{"service/bin_landing.go:sendPickup"}},
	}
	releasedRE := regexp.MustCompile(`\bReleased:\s+true`)
	for key, body := range bodies {
		for _, o := range only {
			if strings.Contains(body, o.text) && !slices.Contains(o.in, key) {
				t.Errorf("%s holds %q, which only %v may: the cart word has one sender (sendCartWord)", key, o.text, o.in)
			}
		}
		if releasedRE.MatchString(body) && key != "service/bin_landing.go:sendReleased" {
			t.Errorf("%s writes a Released; only sendReleased may, through sendCartWord", key)
		}
	}
	for _, o := range only {
		for _, key := range o.in {
			if !strings.Contains(bodies[key], o.text) {
				t.Errorf("%s no longer holds %q: repoint the one-sender row", key, o.text)
			}
		}
	}
}

// funcBodies is every function body in the non-test Go files under each of
// dirs (relative to root), by "path:Name", path relative to root and
// slash-separated; testdata folders and any folder named in skip are not
// walked. It reads bodies as text, comments included. The censuses of this
// file share it.
func funcBodies(t *testing.T, root string, dirs []string, skip ...string) map[string]string {
	t.Helper()
	bodies := map[string]string{}
	fset := token.NewFileSet()
	for _, dir := range dirs {
		err := filepath.Walk(filepath.Join(root, dir), func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() {
				if info.Name() == "testdata" || slices.Contains(skip, info.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, rerr := os.ReadFile(path)
			if rerr != nil {
				return rerr
			}
			rel, rerr := filepath.Rel(root, path)
			if rerr != nil {
				return rerr
			}
			rel = filepath.ToSlash(rel)
			f, perr := parser.ParseFile(fset, path, src, 0)
			if perr != nil {
				return perr
			}
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				bodies[rel+":"+fn.Name.Name] = string(src[fset.Position(fn.Body.Pos()).Offset:fset.Position(fn.Body.End()).Offset])
			}
			return nil
		})
		testutil.MustNoErr(t, err, "walk "+dir)
	}
	return bodies
}

// workModules is the modules go.work at root uses, as its use lines name them:
// every module of the repository, read from the file that defines them.
func workModules(t *testing.T, root string) []string {
	t.Helper()
	work, err := os.ReadFile(filepath.Join(root, "go.work"))
	testutil.MustNoErr(t, err, "read go.work")
	var mods []string
	for line := range strings.SplitSeq(string(work), "\n") {
		if m, ok := strings.CutPrefix(strings.TrimSpace(line), "./"); ok {
			mods = append(mods, m)
		}
	}
	if !slices.Contains(mods, "shingo-core") || !slices.Contains(mods, "shingo-edge") || len(mods) < 5 {
		t.Fatalf("go.work names modules %v: a census of every module needs all five", mods)
	}
	return mods
}

// TestPlacement_EveryWriterOfANodeWritesItsPlacementOrIsExempt: every function,
// in every module, that writes where a bin is (an UPDATE of bins setting
// node_id, an INSERT into bins naming it) or draws a placement stamp (nextval
// of bin_placement_seq, or helpers.ArrivalReturningSQL, which draws one) writes
// its placement row in its own body (WritePlacementTx: PlaceBinTx's callers
// reach it through PlaceBinTx), or is exempt here by name with the reason. A
// writer added with neither fails here, naming itself; an exemption whose
// function no longer writes fails as dead.
func TestPlacement_EveryWriterOfANodeWritesItsPlacementOrIsExempt(t *testing.T) {
	t.Parallel()
	exempt := map[string]string{
		"shingo-core/store/bins/bins.go:TakeOffDeck": "a deck read empty: a robot's carrier node to _TRANSIT, two nodes no station claims",
		"shingo-core/store/internal/helpers/helpers.go:EvictStaleGhostBinsTx": "the ghost eviction, inside PlaceBinTx: the arrival's own " +
			"placement at that node ends the stay of every other cart Core held there " +
			"(TestPlacement_AnArrivalAtANodeHoldingAnotherCartEndsThatCartsStay); a row of its own would put two rows on one stamp",
		"shingo-core/store/bins/bins.go:Create":        "the seeder's and the test fixtures' create, which draws no stamp; Core's pages create through CreateAt",
		"shingo-core/store/bins/bins.go:MoveToTransit": "the old lift, which draws no stamp; no production caller (test fixtures), BinService.Lift is the lift",
	}
	// The writers that must be found writing, so a needle that stops matching
	// fails here rather than passing on nothing.
	placing := []string{
		"shingo-core/store/internal/helpers/place_bin.go:PlaceBinTx",
		"shingo-core/store/bins/bins.go:move",
		"shingo-core/store/bins/bins.go:LiftToTransitTx",
		"shingo-core/store/bins/bins.go:Retire",
		"shingo-core/store/bins/bins.go:RecoverToNode",
		"shingo-core/store/bins/bins.go:CreateAt",
		"shingo-core/service/bin_landing.go:Reseat",
		"shingo-core/store/plantclaims/claim_placements.go:placeClaimedCarts",
	}
	root := filepath.Join("..", "..")
	bodies := funcBodies(t, root, workModules(t, root), "node_modules")
	writeRE := regexp.MustCompile(`(?is)\bupdate\s+bins\s+(?:\w+\s+)?set\b[^` + "`" + `]*?\bnode_id\s*=` +
		`|\binsert\s+into\s+bins\s*\([^)]*\bnode_id\b` +
		`|nextval\('bin_placement_seq'\)|\bArrivalReturningSQL\b`)
	writes := map[string]bool{}
	for key, body := range bodies {
		if writeRE.MatchString(body) {
			writes[key] = true
		}
	}
	for _, key := range placing {
		if !writes[key] {
			t.Errorf("%s no longer reads as a writer of a bin's node: the census's needle stopped matching it, and "+
				"a census that finds nothing passes on nothing; repoint the needle or the list", key)
		}
	}
	var offenders []string
	for key := range writes {
		if _, ok := exempt[key]; ok {
			continue
		}
		if !strings.Contains(bodies[key], "WritePlacementTx(") {
			offenders = append(offenders, key)
		}
	}
	sort.Strings(offenders)
	for _, key := range offenders {
		t.Errorf("%s writes where a bin is, or draws a placement stamp, and writes no placement: lock the "+
			"stations first and write the row in the move's transaction (helpers.LockMovesTx, "+
			"helpers.WritePlacementTx), or exempt it here by name with the reason", key)
	}
	for key, why := range exempt {
		if !writes[key] {
			t.Errorf("%s is exempt (%s) but no longer writes a bin's node: delete the exemption", key, why)
		}
	}
}
