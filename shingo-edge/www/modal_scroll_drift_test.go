package www

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestModalDeclaresScrollContainment holds .modal to a max-height and a flex
// column, its body to overflow-y: auto and min-height: 0, and its header and
// footer to flex: 0 0 auto, so a modal taller than the viewport scrolls inside
// itself and Save stays on screen. It reads the stylesheet, so it answers "are
// the declarations there", not "is Save on screen": only a render (a headless
// Chrome measurement of the modal) settles that.
//
// Scar: .modal declared neither max-height nor overflow inside a fixed,
// centred overlay, so a 939 px claim modal lost its header above the screen
// and its footer below on 768- and 800-high laptops and HMIs; on a 1080p
// desktop it fit, which is why it went unnoticed.
func TestModalDeclaresScrollContainment(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile("static/css/shingoedge.css")
	testutil.MustNoErr(t, err, "read shingoedge.css")
	css := string(body)

	block := func(selector string) string {
		re := regexp.MustCompile(`(?ms)^` + regexp.QuoteMeta(selector) + `\s*\{(.*?)\}`)
		m := re.FindStringSubmatch(css)
		if m == nil {
			t.Fatalf("selector %q not found in shingoedge.css — if it was renamed, move this guard with it", selector)
		}
		return m[1]
	}

	modal := block(".modal")
	for _, decl := range []string{"max-height", "display: flex", "flex-direction: column"} {
		if !strings.Contains(modal, decl) {
			t.Errorf(".modal is missing %q. Without it a tall modal overflows the viewport in both "+
				"directions and the footer — the Save button — goes off screen. Restore it in "+
				"static/css/shingoedge.css.", decl)
		}
	}

	// The scrolling region, in both spellings: the style guide prescribes
	// .modal-body, and older modals use .card-body.
	scroll := block(".modal > .card-body,\n.modal > .modal-body")
	for _, decl := range []string{"overflow-y: auto", "min-height: 0"} {
		if !strings.Contains(scroll, decl) {
			t.Errorf("the modal body rule is missing %q. min-height:0 is load-bearing: a flex item "+
				"defaults to min-height:auto, refuses to shrink below its content, and reinstates "+
				"the overflow this rule exists to remove.", decl)
		}
	}

	for _, sel := range []string{".modal-header", ".modal-footer"} {
		if !strings.Contains(block(sel), "flex: 0 0 auto") {
			t.Errorf("%s must not shrink (flex: 0 0 auto) — it is pinned around the scrolling body.", sel)
		}
	}
}
