//go:build docker

package www

// wiki_test.go - the wiki viewer's pins: the index lists the folder's pages,
// a page renders its markdown with the [[wikilinks]] turned into links the
// viewer follows, and the path cannot leave the wiki folder. The fixture is
// a tiny wiki under a temp dir so the test owns its files. Docker-tagged to
// match the router fixture helpers it borrows.
//
// NOT t.Parallel: the fixture swaps the package's wikiRoot, and three tests
// swapping one global at once 404 each other - a paused test resumes against
// a temp dir another test's cleanup has deleted (the flake the race shard
// and the docker tier both caught).

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func wikiTestRouter(t *testing.T) http.Handler {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "Core"), 0o755); err != nil {
		t.Fatal(err)
	}
	home := "# Home\n\nStart with [[Core/Daily AMR Reports]].\n"
	if err := os.WriteFile(filepath.Join(root, "Home.md"), []byte(home), 0o644); err != nil {
		t.Fatal(err)
	}
	page := "# Daily AMR Reports\n\nOne row per robot. The flagging line is 70.\n"
	if err := os.WriteFile(filepath.Join(root, "Core", "Daily AMR Reports.md"), []byte(page), 0o644); err != nil {
		t.Fatal(err)
	}
	old := wikiRoot
	wikiRoot = root
	t.Cleanup(func() { wikiRoot = old })

	h, _ := testHandlersForPages(t)
	return realRouterFor(t, h)
}

func TestWiki_IndexListsPages(t *testing.T) {
	router := wikiTestRouter(t)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/wiki", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /wiki = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Home", "Daily AMR Reports"} {
		if !strings.Contains(body, want) {
			t.Errorf("the index does not list %q", want)
		}
	}
}

func TestWiki_PageRendersAndLinkizes(t *testing.T) {
	router := wikiTestRouter(t)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/wiki/Home.md", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /wiki/Home.md = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	// The wikilink became a viewer link — extensionless (the handler appends
	// the .md it reads from), spaces encoded.
	if !strings.Contains(body, "Core/Daily%20AMR%20Reports") {
		t.Errorf("the [[wikilink]] did not become a viewer link")
	}
	if !strings.Contains(body, "<h1") {
		t.Errorf("the markdown did not render (no heading)")
	}

	// The linked page renders too.
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/wiki/"+"Core/Daily%20AMR%20Reports.md", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET the linked page = %d, want 200", rec2.Code)
	}
	if !strings.Contains(rec2.Body.String(), "One row per robot") {
		t.Errorf("the page's body did not render")
	}
}

func TestWiki_RefusesToLeaveTheFolder(t *testing.T) {
	router := wikiTestRouter(t)
	for _, path := range []string{
		"/wiki/..%2F..%2Fgo.mod",
		"/wiki/..%5C..%5Cgo.mod",
		"/wiki/Core/../../go.mod",
		"/wiki/Core",        // a folder, not a page
		"/wiki/Not-Here.md", // absent
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}
}
