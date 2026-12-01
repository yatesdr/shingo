package www

import (
	"testing"

	"shingo/protocol/testutil"
	"shingo/shared/assets/assetcheck"
)

// TestTemplates_OnlyTheHandlersHashForm holds every template to the one way
// of naming a static file: a src or href is {{assetURL "/static/…"}} on a file
// the handler serves, which renders the hashed URL cached for good; a module
// entry is an inline import of a plain URL after the page's import map, not a
// src tag; every importMap argument is a plain URL the handler serves. Any
// other form is a way back to a full download per view or two instances of a
// module: a plain URL in a tag revalidates on every view, a hand-written hash
// goes stale on the next change, and a src module tag is one URL with the map
// and another without. Read from source, so a tag on a branch the render
// tests never take is held too.
func TestTemplates_OnlyTheHandlersHashForm(t *testing.T) {
	problems, err := assetcheck.Templates(templateFS, staticAssets(), "templates/*.html", "templates/partials/*.html")
	testutil.MustNoErr(t, err, "")
	for _, p := range problems {
		t.Error(p)
	}
}
