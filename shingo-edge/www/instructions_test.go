package www

// instructions_test.go — the board's Instructions reader: the index lists
// the folder's pages, a page renders its markdown with the [[wikilinks]]
// turned into links the reader follows, and the path cannot leave the
// folder. The fixture is a tiny Instructions folder under a temp dir so the
// test owns its files. The reader reads no database and needs no engine —
// these run untagged, like the pages they serve.
//
// NOT t.Parallel: the fixture swaps the package's instructionsRoot, and two
// tests swapping one global at once 404 each other (the wiki viewer's test
// learned this the hard way; see shingo-core's wiki_test.go).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"shingo/protocol/testutil"
	"shingoedge/domain"
)

// chiRouterForInstructions is the three routes over a bare Handlers: the
// instructions handlers read a folder and touch nothing else on Handlers.
func chiRouterForInstructions(t *testing.T) http.Handler {
	t.Helper()
	r := chi.NewRouter()
	h := &Handlers{}
	r.Get("/instructions", h.handleInstructionsIndex)
	r.Get("/instructions/*", h.handleInstructionsPage)
	r.Get("/instructions-media/*", h.handleInstructionsMedia)
	return r
}

func instructionsFixture(t *testing.T) http.Handler {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "Presses & Lines"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "Stage 2"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(rel, body string) {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("Presses & Lines/Lineside Bin Cards.md", "# Lineside Bin Cards\n\nTap the card, then CLEAR.\n\nSee [[Stage 2/The Bin Hold]].\n")
	write("Stage 2/The Bin Hold.md", "# The Bin Hold\n\nThe tile wears HOLDING.\n")
	// A page's embedded media: a PNG the reader's img tags load, and a file
	// that must NOT serve through the media door — a page's source is the
	// renderer's to hand out, never a download.
	if err := os.MkdirAll(filepath.Join(root, "Presses & Lines", "media"), 0o755); err != nil {
		t.Fatal(err)
	}
	write("Presses & Lines/media/tap.png", "PNG-BYTES")
	write("Presses & Lines/Lineside Bin Cards.md.bak", "not a page")

	old := instructionsRoot
	instructionsRoot = root
	t.Cleanup(func() { instructionsRoot = old })
	return chiRouterForInstructions(t)
}

// serial: the fixture swaps the package's instructionsRoot; two swaps at once 404 each other.
func TestInstructions_IndexListsTheStationsTypes(t *testing.T) {
	rec := httptest.NewRecorder()
	instructionsFixture(t).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/instructions", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /instructions = %d, want 200", rec.Code)
	}
	var topics []struct {
		Name  string `json:"name"`
		Title string `json:"title"`
		Group string `json:"group"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&topics); err != nil {
		t.Fatalf("decode the index: %v", err)
	}
	// No station named: an empty list, never a catch-all — a screen sees
	// only the types it matches.
	if len(topics) != 0 {
		t.Fatalf("index with no station = %+v, want empty", topics)
	}
	// A station named but unbuilt by this bare Handlers: still an empty
	// list, never a refusal — the menu must open on every screen.
	rec = httptest.NewRecorder()
	instructionsFixture(t).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/instructions?station=7", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /instructions?station=7 = %d, want 200", rec.Code)
	}
	topics = nil
	if err := json.NewDecoder(rec.Body).Decode(&topics); err != nil {
		t.Fatalf("decode the station index: %v", err)
	}
	if len(topics) != 0 {
		t.Fatalf("station index = %+v, want empty (the bare fixture builds no station)", topics)
	}
}

// serial: the fixture swaps the package's instructionsRoot.
func TestInstructions_PageRendersAndLinkizes(t *testing.T) {
	// The page's URL carries its group's folder; the & and the spaces escape.
	rec := httptest.NewRecorder()
	instructionsFixture(t).ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/instructions/Presses%20%26%20Lines/Lineside%20Bin%20Cards", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET the page = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	// The [[wikilink]] became a link the reader follows — the folder is part
	// of the target, extensionless (the handler appends the .md it reads
	// from), spaces encoded.
	if !strings.Contains(body, "/instructions/Stage%202/The%20Bin%20Hold") {
		t.Errorf("the [[wikilink]] did not become a reader link")
	}
	if !strings.Contains(body, "<h1") {
		t.Errorf("the markdown did not render (no heading)")
	}
	// The answer is the fragment only: no document chrome, no script.
	if strings.Contains(body, "<script") || strings.Contains(body, "<html") {
		t.Errorf("the page is not a fragment: the pop-up carries the chrome")
	}
}

// serial: the fixture swaps the package's instructionsRoot.
func TestInstructions_RefusesToLeaveTheFolder(t *testing.T) {
	router := instructionsFixture(t)
	for _, path := range []string{
		"/instructions/..%2F..%2Fgo.mod",
		"/instructions/Presses%20%26%20Lines/../../go.mod",
		"/instructions/Presses%20%26%20Lines", // a folder, not a page
		"/instructions/Not-Here.md",           // absent
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}
}

// classifyInstructionGroups pins the screen-type read over a built view: a
// claim station is a press screen, a stage pair answers both halves, an all-
// loader station is a board, and a dedicated-position loader is a home. Pure
// over the view, so the pins need no engine.
func TestInstructions_ClassifyScreenTypes(t *testing.T) {
	t.Parallel()
	tile := func(loader *domain.TileLoader) domain.StationNodeView {
		return domain.StationNodeView{Loader: loader}
	}
	press := &domain.OperatorStationView{Nodes: []domain.StationNodeView{tile(nil)}}
	if got := classifyInstructionGroups(press); !slices.Equal(got, []string{"Press and Assembly"}) {
		t.Errorf("a claim station = %v, want Press and Assembly", got)
	}
	stagePair := &domain.OperatorStationView{Nodes: []domain.StationNodeView{
		tile(&domain.TileLoader{LeavesBare: true}), tile(&domain.TileLoader{TakesBare: true}),
	}}
	// A stage pair's every tile is a loader's, so it is also a board — the
	// stage-2 board the render draws.
	if got := classifyInstructionGroups(stagePair); !slices.Equal(got, []string{"Stage 1", "Stage 2", "Loader Boards"}) {
		t.Errorf("a stage pair = %v, want both halves and the board", got)
	}
	board := &domain.OperatorStationView{Nodes: []domain.StationNodeView{
		tile(&domain.TileLoader{Role: "produce"}), tile(&domain.TileLoader{Role: "produce"}),
	}}
	if got := classifyInstructionGroups(board); !slices.Equal(got, []string{"Loader Boards"}) {
		t.Errorf("an all-loader station = %v, want Loader Boards", got)
	}
	home := &domain.OperatorStationView{Nodes: []domain.StationNodeView{
		tile(&domain.TileLoader{Layout: "dedicated_positions", Role: "produce"}),
	}}
	// The home tile is a loader's too, so the board group answers with it.
	if got := classifyInstructionGroups(home); !slices.Equal(got, []string{"Dedicated Homes", "Loader Boards"}) {
		t.Errorf("a dedicated home = %v, want Dedicated Homes and the board", got)
	}
}

// TestInstructions_DuplicateNamesAgree is the drift guard: the same page name
// in two groups' folders must be byte-identical, so a copy made to tailor a
// second screen cannot silently diverge from the first. Two different files
// is fine - the guard only answers to the same name.
func TestInstructions_DuplicateNamesAgree(t *testing.T) {
	t.Parallel()
	// The repo's real Instructions folder, found from the module root: the
	// default relative root only resolves inside a checkout's module subdir.
	root, err := filepath.Abs(filepath.Join("..", "..", "wiki", "Instructions"))
	testutil.MustNoErr(t, err, "resolve the repo's Instructions folder")
	if _, err := os.Stat(root); err != nil {
		t.Skipf("no Instructions folder at %s (not a repo checkout): %v", root, err)
	}
	old := instructionsRoot
	instructionsRoot = root
	t.Cleanup(func() { instructionsRoot = old })

	dirs, err := os.ReadDir(root)
	testutil.MustNoErr(t, err, "read the Instructions root")
	type copy_ struct{ path, body string }
	byName := map[string][]copy_{}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(root, d.Name()))
		testutil.MustNoErr(t, err, "read "+d.Name())
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".md") {
				continue
			}
			body, err := os.ReadFile(filepath.Join(root, d.Name(), f.Name()))
			testutil.MustNoErr(t, err, "read "+d.Name()+"/"+f.Name())
			byName[f.Name()] = append(byName[f.Name()], copy_{filepath.Join(d.Name(), f.Name()), string(body)})
		}
	}
	for name, copies := range byName {
		for i := 1; i < len(copies); i++ {
			if copies[i].body != copies[0].body {
				t.Errorf("%s exists twice and the copies disagree: %s and %s. Edit one to match the other, or rename one.",
					name, copies[0].path, copies[i].path)
			}
		}
	}
}

// TestInstructions_MediaServesAndRefuses is the media door's PIN: a page's
// embedded image serves with its image content type, a path cannot leave
// the folder, and a page's source never serves as a download. NOT
// t.Parallel: the fixture swaps the package's instructionsRoot, and two
// tests swapping one global at once 404 each other.
func TestInstructions_MediaServesAndRefuses(t *testing.T) {
	srv := instructionsFixture(t)

	// The image serves, as an image.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/instructions-media/Presses%20&%20Lines/media/tap.png", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET the png = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Errorf("content type = %q, want image/png", ct)
	}
	if rec.Body.String() != "PNG-BYTES" {
		t.Errorf("body = %q, want the file's bytes", rec.Body.String())
	}

	// A page's source is the renderer's, never a download.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/instructions-media/Presses%20&%20Lines/Lineside%20Bin%20Cards.md", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET a .md through the media door = %d, want 404", rec.Code)
	}

	// Any other file the table does not name serves as octet-stream.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/instructions-media/Presses%20&%20Lines/Lineside%20Bin%20Cards.md.bak", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET the .bak = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("content type = %q, want application/octet-stream", ct)
	}

	// The path cannot leave the folder.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/instructions-media/../instructions_test.go", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET out of the folder = %d, want 404", rec.Code)
	}
}
