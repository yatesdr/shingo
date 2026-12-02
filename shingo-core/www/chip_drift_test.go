package www

import (
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingo/shared"
)

// TestEveryChipModifierHasAStylesheetRule asserts that every `.chip-<x>`
// applied alongside the base `.chip` class in a template or page JS file has a
// rule in some stylesheet this surface loads. A modifier with no rule renders
// as a bare pill the colour of the page behind it.
//
// Scar: `.chip-warn` was used by inventory.js for two releases with no rule in
// any stylesheet, a pill nobody could see until someone squinted at the page.
//
// A modifier assembled at runtime (`'chip chip-' + tone`) has no literal to
// match and is invisible to this scan: a small map of literal class names
// should stand in for the concatenation.
func TestEveryChipModifierHasAStylesheetRule(t *testing.T) {
	css := loadAllCSS(t)

	used := map[string][]string{} // modifier -> files that use it
	scanChipUse(t, templateFS, "templates", used)
	scanChipUse(t, staticFS, "static", used)

	if len(used) == 0 {
		t.Fatal("no chip usage found at all — the scanner has drifted from the markup, which makes this test a no-op")
	}

	for mod, files := range used {
		if !shared.CSSDeclaresClass(css, mod) {
			t.Errorf("%s is applied in %s but no stylesheet declares it — it renders as a bare .chip, invisible against the page.\n"+
				"  Add a rule to shared/components.css beside .chip-ok / .chip-err.",
				mod, strings.Join(files, ", "))
		}
	}
}

// scanChipUse records every chip modifier used in fsys under root.
func scanChipUse(t *testing.T, fsys fs.FS, root string, into map[string][]string) {
	t.Helper()
	err := fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if ext := filepath.Ext(p); ext != ".html" && ext != ".js" {
			return nil
		}
		if strings.Contains(p, "/vendor/") || strings.HasSuffix(p, ".min.js") {
			return nil
		}
		body, err := fs.ReadFile(fsys, p)
		if err != nil {
			t.Errorf("read %s: %v", p, err)
			return nil
		}
		for _, mod := range shared.ChipModifiers(string(body)) {
			into[mod] = append(into[mod], p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
}

// loadAllCSS concatenates every stylesheet this surface can load: the shared
// component/token sheets and Core's own static CSS. A rule anywhere in that
// set makes the class reachable, which is what the test asks.
func loadAllCSS(t *testing.T) string {
	t.Helper()
	var b strings.Builder

	err := fs.WalkDir(shared.Files, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".css" {
			return err
		}
		body, err := fs.ReadFile(shared.Files, p)
		if err != nil {
			return err
		}
		b.Write(body)
		b.WriteString("\n")
		return nil
	})
	testutil.MustNoErr(t, err, "walk shared CSS")

	err = fs.WalkDir(staticFS, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".css" {
			return err
		}
		body, err := fs.ReadFile(staticFS, p)
		if err != nil {
			return err
		}
		b.Write(body)
		b.WriteString("\n")
		return nil
	})
	testutil.MustNoErr(t, err, "walk static CSS")

	if b.Len() == 0 {
		t.Fatal("no CSS loaded — the test would pass vacuously")
	}
	return b.String()
}
